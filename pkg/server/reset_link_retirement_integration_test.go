package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/clientip"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/credential/password"
	"prohibitorum/pkg/credential/totp"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
	sessstore "prohibitorum/pkg/session"
)

// newResetLinkPostgresServer wires the handlers that issue, complete and stop
// reset links against a real database, with one fresh account.
func newResetLinkPostgresServer(t *testing.T, role string) (*Server, int32) {
	t.Helper()
	databaseURL := os.Getenv("PROHIBITORUM_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("PROHIBITORUM_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	queries := db.New(pool)

	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	var targetID int32
	if err := pool.QueryRow(ctx, `
		INSERT INTO account (username, display_name, webauthn_user_handle, role)
		VALUES ($1, 'Reset target', $2, $3) RETURNING id`, "reset_"+hex.EncodeToString(raw), raw, role).Scan(&targetID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM account WHERE id = $1`, targetID) })

	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		t.Fatal(err)
	}
	totpCfg := configx.TOTPConfig{DefaultPeriod: 30, DefaultDigits: 6, DefaultAlgorithm: "SHA1", DriftSteps: 1, RecoveryCodeCount: 10, Issuer: "Prohibitorum"}
	schedule := []time.Duration{0, 0, time.Second}
	pwParams := configx.PasswordHashParams{MemoryKiB: 8 * 1024, Iterations: 1, Parallelism: 1}
	cfg := &configx.Config{
		SessionTTL:         time.Hour,
		TOTP:               totpCfg,
		Auth:               configx.AuthConfig{ThrottleSchedule: schedule, PartialSessionTTL: 5 * time.Minute, SudoTTL: 5 * time.Minute},
		PasswordHashParams: pwParams,
		PublicOrigins:      []string{"https://idp.example.com"},
	}
	auditWriter := audit.NewWriter(queries)
	throttle := authn.NewThrottle(queries, schedule, auditWriter)
	kvStore := kv.NewMemoryStore()
	return &Server{
		config:        cfg,
		queries:       queries,
		dbPool:        pool,
		kvStore:       kvStore,
		sessionStore:  sessstore.NewSessionStore(kvStore, queries, cfg.SessionTTL, cfg.SessionTTL),
		rateLimiter:   authn.NewRateLimiter(),
		passwordStore: password.NewStore(queries, pwParams, throttle, auditWriter),
		totpStore:     totp.NewStore(queries, &totp.PoolTxRunner{Pool: pool, Queries: queries}, map[int][]byte{1: dek}, totpCfg, throttle, auditWriter),
		throttle:      throttle,
		Audit:         auditWriter,
		clientIP:      clientip.NewResolver(directStore{}),
	}, targetID
}

func reissueResetLink(t *testing.T, s *Server, accountID int32) string {
	t.Helper()
	in := &reissueEnrollmentIn{}
	in.Body.ID = accountID
	out, err := s.handleReissueEnrollment(context.Background(), in)
	if err != nil {
		t.Fatalf("reissue: %v", err)
	}
	return out.Body.URL[strings.LastIndex(out.Body.URL, "/")+1:]
}

func resetLinkUsable(t *testing.T, s *Server, token string) bool {
	t.Helper()
	e, err := s.queries.GetEnrollmentByToken(context.Background(), token)
	if err != nil {
		t.Fatalf("load %s…: %v", token[:4], err)
	}
	return !e.ConsumedAt.Valid
}

func completePasswordTOTPReset(t *testing.T, s *Server, token string) int {
	t.Helper()
	secret, code := passwordTOTPCandidate(t, s)
	w := httptest.NewRecorder()
	s.handleEnrollmentPasswordTOTPVerifyHTTP(w, passwordTOTPVerifyRequest(token, "", "a-new-password!", secret, code))
	return w.Code
}

// TestReissueRetiresEarlierResetLinkPostgres: reissuing replaces the link —
// the earlier one no longer completes a reset (PHB-206).
func TestReissueRetiresEarlierResetLinkPostgres(t *testing.T) {
	s, targetID := newResetLinkPostgresServer(t, "admin")
	t1 := reissueResetLink(t, s, targetID)
	t2 := reissueResetLink(t, s, targetID)
	if resetLinkUsable(t, s, t1) || !resetLinkUsable(t, s, t2) {
		t.Fatalf("after reissue: t1 usable=%v t2 usable=%v, want false/true", resetLinkUsable(t, s, t1), resetLinkUsable(t, s, t2))
	}
	if code := completePasswordTOTPReset(t, s, t1); code == http.StatusOK {
		t.Fatal("the superseded link completed a reset")
	}
	if code := completePasswordTOTPReset(t, s, t2); code != http.StatusOK {
		t.Fatalf("the current link: status %d", code)
	}
}

// TestCompletedResetRetiresOtherLinksAndLockoutsPostgres: once the owner
// completes a reset, every other reset link for the account is dead and the
// account's sign-in lockouts are gone (PHB-206, PHB-245).
func TestCompletedResetRetiresOtherLinksAndLockoutsPostgres(t *testing.T) {
	s, targetID := newResetLinkPostgresServer(t, "user")
	ctx := context.Background()
	used := reissueResetLink(t, s, targetID)
	// A second link issued outside the reissue path (an older build, the CLI).
	if _, err := s.dbPool.Exec(ctx, `
		INSERT INTO enrollment (token, intent, target_account_id, expires_at)
		VALUES ($1, 'reset', $2, now() + interval '1 hour')`, "spare-"+used, targetID); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		a, err := s.throttle.Begin(ctx, targetID, "password")
		if err != nil {
			t.Fatal(err)
		}
		a.Failed(ctx)
	}
	if code := completePasswordTOTPReset(t, s, used); code != http.StatusOK {
		t.Fatalf("reset: status %d", code)
	}
	if resetLinkUsable(t, s, "spare-"+used) {
		t.Fatal("another reset link survived a completed reset")
	}
	var rows int
	if err := s.dbPool.QueryRow(ctx, `SELECT count(*) FROM auth_throttle WHERE account_id = $1`, targetID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("auth_throttle rows after reset = %d, want 0", rows)
	}
}

// TestDisablingRetiresResetLinksPostgres: a link issued before the account
// was disabled stays dead after it is re-enabled (PHB-206).
func TestDisablingRetiresResetLinksPostgres(t *testing.T) {
	s, targetID := newResetLinkPostgresServer(t, "user")
	token := reissueResetLink(t, s, targetID)
	setDisabled := func(disabled bool) {
		body, _ := json.Marshal(setAccountDisabledBody{ID: targetID, Disabled: disabled})
		req := httptest.NewRequest(http.MethodPost, "/api/prohibitorum/accounts/set-disabled", bytes.NewReader(body))
		w := httptest.NewRecorder()
		s.handleSetAccountDisabledHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("set-disabled %v: %d %s", disabled, w.Code, w.Body.String())
		}
	}
	setDisabled(true)
	setDisabled(false)
	if resetLinkUsable(t, s, token) {
		t.Fatal("a reset link issued before the account was disabled is usable again")
	}
	if code := completePasswordTOTPReset(t, s, token); code == http.StatusOK {
		t.Fatal("the retired link completed a reset")
	}
}

// TestAdminSignInLocksListAndClearPostgres: the admin view lists the locks
// left by failed attempts, telling a known browser's lock from the shared
// one, and clearing drops every count of the account (PHB-245).
func TestAdminSignInLocksListAndClearPostgres(t *testing.T) {
	s, targetID := newResetLinkPostgresServer(t, "user")
	ctx := context.Background()
	if err := s.queries.TouchTrustedBrowser(ctx, db.TouchTrustedBrowserParams{AccountID: targetID, BrowserHash: "known"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []context.Context{ctx, authn.WithBrowserKey(ctx, "known")} {
		for range 3 {
			a, err := s.throttle.Begin(c, targetID, "password")
			if err != nil {
				t.Fatal(err)
			}
			a.Failed(c)
		}
	}
	out, err := s.handleListAccountSignInLocks(ctx, &accountIDPathIn{ID: targetID})
	if err != nil {
		t.Fatal(err)
	}
	known := 0
	for _, lock := range out.Body.Items {
		if lock.Factor != "password" || lock.FailedAttempts != 3 || !lock.LockedUntil.After(time.Now()) {
			t.Fatalf("lock = %+v", lock)
		}
		if lock.KnownBrowser {
			known++
		}
	}
	if len(out.Body.Items) != 2 || known != 1 {
		t.Fatalf("locks = %+v, want the shared one and the known browser's", out.Body.Items)
	}

	in := &clearSignInLocksIn{}
	in.Body.ID = targetID
	if _, err := s.handleClearAccountSignInLocks(ctx, in); err != nil {
		t.Fatal(err)
	}
	if out, err = s.handleListAccountSignInLocks(ctx, &accountIDPathIn{ID: targetID}); err != nil || len(out.Body.Items) != 0 {
		t.Fatalf("locks after clearing = %+v (%v)", out, err)
	}
	if _, err := s.throttle.Begin(ctx, targetID, "password"); err != nil {
		t.Fatalf("still locked after clearing: %v", err)
	}
}

// TestConcurrentResetCompletionsQueuePostgres: two reset links of one account
// completed at the same time queue on the account row: one completes, the
// other finds its link retired, and neither fails with a deadlock (PHB-206).
func TestConcurrentResetCompletionsQueuePostgres(t *testing.T) {
	s, targetID := newResetLinkPostgresServer(t, "user")
	ctx := context.Background()
	first := reissueResetLink(t, s, targetID)
	second := "spare-" + first
	if _, err := s.dbPool.Exec(ctx, `
		INSERT INTO enrollment (token, intent, target_account_id, expires_at)
		VALUES ($1, 'reset', $2, now() + interval '1 hour')`, second, targetID); err != nil {
		t.Fatal(err)
	}
	for round := range 5 {
		codes := make(chan int, 2)
		start := make(chan struct{})
		for _, token := range []string{first, second} {
			go func() {
				<-start
				codes <- completePasswordTOTPReset(t, s, token)
			}()
		}
		close(start)
		a, b := <-codes, <-codes
		if round == 0 {
			if (a == http.StatusOK) == (b == http.StatusOK) || a == http.StatusInternalServerError || b == http.StatusInternalServerError {
				t.Fatalf("concurrent completions answered %d and %d, want one 200 and one refusal", a, b)
			}
		} else if a == http.StatusOK || b == http.StatusOK {
			t.Fatalf("a retired link completed a reset: %d, %d", a, b)
		}
	}
}

// TestReissueAndDisableQueuePostgres: reissuing a link while the account is
// being disabled never deadlocks.
func TestReissueAndDisableQueuePostgres(t *testing.T) {
	s, targetID := newResetLinkPostgresServer(t, "user")
	for range 10 {
		done := make(chan error, 2)
		go func() {
			in := &reissueEnrollmentIn{}
			in.Body.ID = targetID
			_, err := s.handleReissueEnrollment(context.Background(), in)
			done <- err
		}()
		go func() {
			body, _ := json.Marshal(setAccountDisabledBody{ID: targetID, Disabled: true})
			w := httptest.NewRecorder()
			s.handleSetAccountDisabledHTTP(w, httptest.NewRequest(http.MethodPost, "/api/prohibitorum/accounts/set-disabled", bytes.NewReader(body)))
			if w.Code != http.StatusOK {
				done <- errors.New(w.Body.String())
				return
			}
			done <- nil
		}()
		for range 2 {
			if err := <-done; err != nil {
				t.Fatalf("reissue racing disable: %v", err)
			}
		}
	}
}
