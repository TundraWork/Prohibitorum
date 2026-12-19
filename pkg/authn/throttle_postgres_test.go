package authn_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/db"
)

// throttlePostgres returns queries on the test database and a fresh account.
func throttlePostgres(t *testing.T) (*db.Queries, *pgxpool.Pool, int32) {
	t.Helper()
	url := os.Getenv("PROHIBITORUM_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROHIBITORUM_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	var id int32
	if err := pool.QueryRow(ctx, `
		INSERT INTO account (username, display_name, webauthn_user_handle, role)
		VALUES ($1, 'Throttle', $2, 'user') RETURNING id`, "thr_"+hex.EncodeToString(raw), raw).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM account WHERE id = $1`, id) })
	return db.New(pool), pool, id
}

// TestThrottleReserveIsAtomicPostgres: against the real SQL, a burst of
// concurrent attempts gets exactly the schedule's free attempts plus the one
// that sets the first lock checked; the rest are refused before any check
// (PHB-201).
func TestThrottleReserveIsAtomicPostgres(t *testing.T) {
	q, _, account := throttlePostgres(t)
	th := authn.NewThrottle(q, []time.Duration{0, 0, 15 * time.Minute}, nil)
	ctx := context.Background()
	var checked, locked atomic.Int32
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := th.Begin(ctx, account, "totp")
			if err != nil {
				if ae := authn.AsAuthError(err); ae != nil && ae.Code == "factor_locked" {
					locked.Add(1)
				} else {
					t.Errorf("Begin: %v", err)
				}
				return
			}
			checked.Add(1)
			a.Failed(ctx)
		}()
	}
	wg.Wait()
	if checked.Load() != 3 || locked.Load() != 61 {
		t.Fatalf("checked=%d locked=%d, want 3 and 61", checked.Load(), locked.Load())
	}
}

// TestThrottleBucketsAndQuietPeriodPostgres: a signed-in browser keeps its own
// count, a success clears only its bucket, and a count idle for the quiet
// period starts over (PHB-245).
func TestThrottleBucketsAndQuietPeriodPostgres(t *testing.T) {
	q, pool, account := throttlePostgres(t)
	ctx := context.Background()
	th := authn.NewThrottle(q, []time.Duration{0, 15 * time.Minute}, nil)
	if err := q.TouchTrustedBrowser(ctx, db.TouchTrustedBrowserParams{AccountID: account, BrowserHash: "owner"}); err != nil {
		t.Fatal(err)
	}
	owner := authn.WithBrowserKey(ctx, "owner")
	stranger := authn.WithBrowserKey(ctx, "stranger")
	for range 2 {
		a, err := th.Begin(stranger, account, "password")
		if err != nil {
			t.Fatal(err)
		}
		a.Failed(stranger)
	}
	if _, err := th.Begin(stranger, account, "password"); err == nil {
		t.Fatal("the shared bucket is not locked")
	}
	a, err := th.Begin(owner, account, "password")
	if err != nil {
		t.Fatalf("the owner's browser is locked by others: %v", err)
	}
	a.Succeeded(owner)
	var shared int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM auth_throttle WHERE account_id = $1 AND bucket = ''`, account).Scan(&shared); err != nil || shared != 1 {
		t.Fatalf("shared rows after the owner's success = %d (%v), want 1", shared, err)
	}

	// Idle past the quiet period: the next attempt starts a fresh count.
	if _, err := pool.Exec(ctx, `UPDATE auth_throttle SET last_attempt_at = now() - interval '2 days', locked_until = NULL WHERE account_id = $1`, account); err != nil {
		t.Fatal(err)
	}
	a, err = th.Begin(stranger, account, "password")
	if err != nil {
		t.Fatal(err)
	}
	row, err := q.GetAuthThrottle(ctx, db.GetAuthThrottleParams{AccountID: account, Factor: "password", Bucket: ""})
	if err != nil || row.FailedAttempts != 1 || row.LockedUntil.Valid {
		t.Fatalf("after the quiet period: %+v (%v), want a fresh count of 1", row, err)
	}
	a.NotChecked(stranger)
}

// TestThrottleReleaseRestoresTheBucketPostgres: giving back a charge that set
// a lock removes the lock with it (the real SQL).
func TestThrottleReleaseRestoresTheBucketPostgres(t *testing.T) {
	q, _, account := throttlePostgres(t)
	ctx := context.Background()
	th := authn.NewThrottle(q, []time.Duration{0, 15 * time.Minute}, nil)
	a, err := th.Begin(ctx, account, "password")
	if err != nil {
		t.Fatal(err)
	}
	a.Failed(ctx)
	a, err = th.Begin(ctx, account, "password")
	if err != nil {
		t.Fatal(err)
	}
	a.NotChecked(ctx)
	row, err := q.GetAuthThrottle(ctx, db.GetAuthThrottleParams{AccountID: account, Factor: "password", Bucket: ""})
	if err != nil || row.FailedAttempts != 1 || row.LockedUntil.Valid {
		t.Fatalf("after release: %+v (%v), want 1 attempt and no lock", row, err)
	}
}
