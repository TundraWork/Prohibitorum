package oidc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"prohibitorum/pkg/appaccess"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
	"prohibitorum/pkg/session"
)

// TestForwardAuthSessionsEndWithTheirSignInPostgres is PHB-209 and PHB-233
// against the real session store and session table: signing the account out
// everywhere ends every forward-auth session minted from its sessions, and
// signing out the others spares only those minted from the session kept.
func TestForwardAuthSessionsEndWithTheirSignInPostgres(t *testing.T) {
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
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(nonce)
	host := "fa-" + suffix + ".example.test"
	clientID := "fa-revoke-" + suffix
	var accountID int32
	if err := pool.QueryRow(ctx, `
		INSERT INTO account (username, display_name, webauthn_user_handle)
		VALUES ($1, 'Victim', $2) RETURNING id`, "victim_"+suffix, nonce).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO oidc_client (client_id, display_name, redirect_uris, forward_auth_enabled, forward_auth_host)
		VALUES ($1, 'App', ARRAY[$2], true, $3)`, clientID, ForwardAuthCallbackURI(host), host); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM oidc_client WHERE client_id = $1`, clientID)
		_, _ = pool.Exec(c, `DELETE FROM account WHERE id = $1`, accountID)
	})

	queries := db.New(pool)
	store := kv.NewMemoryStore()
	sessions := session.NewSessionStore(store, queries, time.Hour, time.Hour)
	p := New(&configx.Config{OIDC: configx.OIDCConfig{Issuer: "https://idp.example.test"}, ForwardAuth: configx.ForwardAuthConfig{SessionTTL: time.Hour}},
		queries, store, sessions, nil, authn.NewRateLimiter(), nil, appaccess.NewService(queries))
	client, err := queries.GetForwardAuthClientByHost(ctx, pgtype.Text{String: host, Valid: true})
	if err != nil {
		t.Fatal(err)
	}
	signIn := func() (string, string) {
		t.Helper()
		_, data, err := sessions.Issue(ctx, accountID, "192.0.2.1", "ua", []string{"hwk"}, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := mintFASession(ctx, store, faSession{
			AccountID: accountID, ClientID: clientID, SessionID: data.SessionID,
			ClientCreatedAt: faClientInstance(client), Host: host,
		}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return data.SessionID, tok
	}
	verify := func(tok string) int {
		rec := httptest.NewRecorder()
		p.HandleForwardAuthVerify(rec, faRequest("https", host, "/", faCookie(true, tok)))
		return rec.Code
	}

	kept, keptTok := signIn()
	_, otherTok := signIn()
	_, expiredTok := signIn()
	for _, tok := range []string{keptTok, otherTok, expiredTok} {
		if code := verify(tok); code != http.StatusOK {
			t.Fatalf("before any sign-out: %d", code)
		}
	}
	// A session that expired without being revoked: its KV entry is gone, its
	// row is not stamped, and its forward-auth session lives on until a
	// sign-out reaches the row.
	var expiredSID string
	if err := pool.QueryRow(ctx, `SELECT id FROM session WHERE account_id = $1 ORDER BY created_at DESC LIMIT 1`, accountID).Scan(&expiredSID); err != nil {
		t.Fatal(err)
	}
	for _, rec := range mustList(t, sessions, accountID) {
		if rec.Data.SessionID == expiredSID {
			_ = store.Del(ctx, fmt.Sprintf("session:%d:%s", accountID, rec.Token))
		}
	}

	if _, err := sessions.RevokeOthersForAccount(ctx, accountID, kept); err != nil {
		t.Fatal(err)
	}
	if code := verify(keptTok); code != http.StatusOK {
		t.Fatalf("the kept session's app session after signing out the others: %d", code)
	}
	if code := verify(otherTok); code != http.StatusFound {
		t.Fatalf("another session's app session after signing out the others: %d, want 302", code)
	}
	if code := verify(expiredTok); code != http.StatusFound {
		t.Fatalf("an expired session's app session after signing out the others: %d, want 302", code)
	}

	if _, err := sessions.RevokeAllForAccount(ctx, accountID); err != nil {
		t.Fatal(err)
	}
	if code := verify(keptTok); code != http.StatusFound {
		t.Fatalf("after signing out everywhere: %d, want 302", code)
	}
}

func mustList(t *testing.T, s *session.SessionStore, accountID int32) []session.SessionRecord {
	t.Helper()
	recs, err := s.ListByAccount(context.Background(), accountID)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}
