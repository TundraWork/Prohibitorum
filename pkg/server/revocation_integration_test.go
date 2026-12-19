package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/credential/pat"
)

// TestDisablingRevokesPersonalAccessTokensPostgres is PHB-217: a token issued
// before an account was disabled does not work again once it is enabled.
func TestDisablingRevokesPersonalAccessTokensPostgres(t *testing.T) {
	s, targetID := newResetLinkPostgresServer(t, "user")
	ctx := context.Background()
	raw := "prohibitorum_pat_disable_" + time.Now().Format("150405.000000000")
	if _, err := s.dbPool.Exec(ctx, `
		INSERT INTO personal_access_token (account_id, name, token_hash, token_hint, access)
		VALUES ($1, 'sudo', $2, 'hint', 'sudo')`, targetID, pat.HashToken(raw)); err != nil {
		t.Fatal(err)
	}
	for _, disabled := range []bool{true, false} {
		body, _ := json.Marshal(setAccountDisabledBody{ID: targetID, Disabled: disabled})
		w := httptest.NewRecorder()
		s.handleSetAccountDisabledHTTP(w, httptest.NewRequest(http.MethodPost, "/api/prohibitorum/accounts/set-disabled", bytes.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("set-disabled %v: %d %s", disabled, w.Code, w.Body.String())
		}
	}
	if _, err := s.queries.GetPATByTokenHash(ctx, pat.HashToken(raw)); err == nil {
		t.Fatal("a token issued before the account was disabled works again after it is enabled")
	}
}

// TestResetClearsEveryLocalSignInMethodPostgres is PHB-218 against the
// real tables: whichever way a reset finishes, the earlier password,
// authenticator, recovery codes and passkeys are gone, while linked provider
// identities and personal access tokens stay.
func TestResetClearsEveryLocalSignInMethodPostgres(t *testing.T) {
	s, targetID := newResetLinkPostgresServer(t, "user")
	ctx := context.Background()
	for _, stmt := range []string{
		`INSERT INTO password_credential (account_id, hash) VALUES ($1, 'old-hash')`,
		`INSERT INTO totp_credential (account_id, secret_enc, secret_nonce, key_version, confirmed_at) VALUES ($1, '\x01', '\x02', 1, now())`,
		`INSERT INTO recovery_code (account_id, hash) VALUES ($1, 'old-code')`,
		`INSERT INTO webauthn_credential (account_id, credential_id, public_key, cose_alg, user_handle) VALUES ($1, '\xaa', '\xbb', -7, '\xdd')`,
		`INSERT INTO personal_access_token (account_id, name, token_hash, token_hint, access) VALUES ($1, 'kept', '\xcc', 'hint', 'all_apps')`,
	} {
		if _, err := s.dbPool.Exec(ctx, stmt, targetID); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	tx, err := s.dbPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := settleCompletedReset(ctx, s.queries.WithTx(tx), targetID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int{
		"password_credential": 0, "totp_credential": 0, "recovery_code": 0, "webauthn_credential": 0,
		"personal_access_token": 1,
	} {
		var n int
		if err := s.dbPool.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE account_id = $1`, targetID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Fatalf("%s rows after a completed reset = %d, want %d", table, n, want)
		}
	}
}

// TestCredentialChangeSignsOutOtherSessionsPostgres is PHB-233: changing the
// password on the Security page ends every other session of the account and
// keeps the one that made the change.
func TestCredentialChangeSignsOutOtherSessionsPostgres(t *testing.T) {
	s, targetID := newResetLinkPostgresServer(t, "user")
	ctx := context.Background()
	acct, err := s.queries.GetAccountByID(ctx, targetID)
	if err != nil {
		t.Fatal(err)
	}
	attackerTok, attacker, err := s.sessionStore.Issue(ctx, targetID, "203.0.113.9", "attacker", []string{"hwk"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	_, victim, err := s.sessionStore.Issue(ctx, targetID, "192.0.2.1", "victim", []string{"hwk"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	victim.SudoUntil = time.Now().Add(5 * time.Minute)
	req := httptest.NewRequest(http.MethodPost, "/api/prohibitorum/me/password/set", bytes.NewReader([]byte(`{"password":"brand-new-password-2"}`)))
	req = req.WithContext(authn.WithSession(req.Context(), &authn.Session{Account: &acct, Data: victim}))
	w := httptest.NewRecorder()
	s.handleMePasswordSetHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("password/set: %d %s", w.Code, w.Body.String())
	}
	if _, _, err := s.sessionStore.Load(ctx, targetID, attackerTok, "203.0.113.9", "attacker"); err == nil {
		t.Fatal("another session survived a password change")
	}
	if live, err := s.sessionStore.IsSessionIDLive(ctx, targetID, victim.SessionID); err != nil || !live {
		t.Fatalf("the session that changed the password was signed out: live=%v err=%v", live, err)
	}
	if _, err := s.queries.GetSession(ctx, attacker.SessionID); err == nil {
		t.Fatal("the other session's row is not stamped revoked")
	}
}
