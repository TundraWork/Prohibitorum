package totp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/db"
)

// lockedTOTPFake makes the in-memory TOTP credential fake safe for
// concurrent Verify calls. The throttle itself runs against real Postgres.
type lockedTOTPFake struct {
	mu sync.Mutex
	*fakeQueries
}

func (l *lockedTOTPFake) GetTOTPCredential(ctx context.Context, id int32) (db.TotpCredential, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeQueries.GetTOTPCredential(ctx, id)
}

func (l *lockedTOTPFake) UpdateTOTPLastStep(ctx context.Context, arg db.UpdateTOTPLastStepParams) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeQueries.UpdateTOTPLastStep(ctx, arg)
}

// TestConcurrentVerifyKeepsTOTPLockoutPostgres: with the throttle one failure
// away from a 15-minute lockout, a burst of concurrent Verify calls (one per
// partial token in the real attack) gets exactly one guess checked; every
// other call is refused as locked, including a correct code sent in the same
// burst (PHB-201).
func TestConcurrentVerifyKeepsTOTPLockoutPostgres(t *testing.T) {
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
	q := db.New(pool)

	raw := make([]byte, 8)
	_, _ = rand.Read(raw)
	var accountID int32
	if err := pool.QueryRow(ctx, `INSERT INTO account (username, display_name, webauthn_user_handle)
		VALUES ($1, 'victim', $2) RETURNING id`, "victim-"+hex.EncodeToString(raw), raw).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM account WHERE id=$1`, accountID) })

	// Production-like ladder: two free failures, then 15 minutes.
	schedule := []time.Duration{0, 0, 15 * time.Minute}
	w := audit.NewWriter(q)
	throttle := authn.NewThrottle(q, schedule, w)

	// Pre-seed: two failures already recorded, lockout expired -> the very
	// next failure must lock the factor for 15 minutes.
	if _, err := pool.Exec(ctx, `INSERT INTO auth_throttle (account_id, factor, failed_attempts, locked_until)
		VALUES ($1, 'totp', 2, now() - interval '1 second')`, accountID); err != nil {
		t.Fatal(err)
	}

	f := &lockedTOTPFake{fakeQueries: newFakeQueries()}
	dek := make([]byte, 32)
	_, _ = rand.Read(dek)
	cfg := configx.TOTPConfig{DefaultPeriod: 30, DefaultDigits: 6, DefaultAlgorithm: "SHA1", DriftSteps: 1, RecoveryCodeCount: 10, Issuer: "Prohibitorum"}
	s := NewStore(f, &fakeTxRunner{q: f.fakeQueries}, map[int][]byte{1: dek}, cfg, throttle, w)
	at := time.Now()
	s.now = func() time.Time { return at }
	if _, err := beginTestEnrollment(s, ctx, accountID, "victim"); err != nil {
		t.Fatal(err)
	}
	f.totpRow.ConfirmedAt = pgtype.Timestamptz{Time: at, Valid: true}
	correct := codeAt(t, dek, *f.totpRow, accountID, at, 0)
	valid := map[string]bool{}
	for d := int64(-1); d <= 1; d++ {
		valid[codeAt(t, dek, *f.totpRow, accountID, at, d)] = true
	}

	const N = 200
	guesses := make([]string, 0, N)
	for i := 0; len(guesses) < N-1; i++ {
		g := fmt.Sprintf("%06d", i)
		if !valid[g] {
			guesses = append(guesses, g)
		}
	}
	// Attacker's correct guess sits in the second half of the burst.
	guesses = append(guesses[:N/2], append([]string{correct}, guesses[N/2:]...)...)

	var (
		wg                         sync.WaitGroup
		mu                         sync.Mutex
		evaluatedWrong, locked     int
		correctAccepted, other     int
		start                      = make(chan struct{})
	)
	for _, g := range guesses {
		wg.Add(1)
		go func(code string) {
			defer wg.Done()
			<-start
			_, err := s.Verify(ctx, accountID, code)
			mu.Lock()
			defer mu.Unlock()
			var ae *authn.AuthError
			switch {
			case err == nil:
				correctAccepted++
			case errors.Is(err, ErrTOTPInvalidCode):
				evaluatedWrong++
			case errors.As(err, &ae) && ae.Code == "factor_locked":
				locked++
			default:
				other++
				t.Logf("other error: %v", err)
			}
		}(g)
	}
	close(start)
	wg.Wait()

	var attempts int32
	_ = pool.QueryRow(ctx, `SELECT COALESCE((SELECT failed_attempts FROM auth_throttle WHERE account_id=$1 AND factor='totp'), -1)`, accountID).Scan(&attempts)
	t.Logf("burst=%d evaluated_wrong=%d factor_locked=%d correct_accepted=%d other=%d throttle_failed_attempts_after=%d",
		N, evaluatedWrong, locked, correctAccepted, other, attempts)

	// Serial semantics: exactly one guess checked, then the 15-minute lock.
	if evaluatedWrong+correctAccepted != 1 || locked != N-1 || other != 0 {
		t.Fatalf("checked=%d locked=%d other=%d, want 1, %d, 0", evaluatedWrong+correctAccepted, locked, other, N-1)
	}
	if attempts != 3 {
		t.Fatalf("throttle count after the burst = %d, want 3", attempts)
	}
}
