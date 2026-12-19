package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"prohibitorum/pkg/appaccess"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/credential/pat"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
	oidcop "prohibitorum/pkg/protocol/oidc"
)

// TestForwardAuthHostVariantCannotClaimAnotherAppPostgres is PHB-202: no write
// may store one forward-auth application's host under a different spelling
// (case, trailing dot, port) for another, and so have verify apply the other
// application's policy to requests routed to it. Only an admin may change a
// forward-auth host at all (PHB-220), so the spellings are tried as an admin;
// the manager of the weak application is refused before any of them.
func TestForwardAuthHostVariantCannotClaimAnotherAppPostgres(t *testing.T) {
	pool := enrollmentLockTestPool(t)
	ctx := context.Background()
	_, suffix := enrollmentLockNonce(t)

	var attackerID int32
	if err := pool.QueryRow(ctx, `
		INSERT INTO account (username, display_name, webauthn_user_handle, role)
		VALUES ($1, 'Attacker', $2, 'user') RETURNING id`, "attacker-"+suffix, []byte("h-"+suffix)).Scan(&attackerID); err != nil {
		t.Fatal(err)
	}
	strictID, weakID := "strict-"+suffix, "weak-"+suffix
	strictHost, weakHost := "strict-"+suffix+".example.com", "weak-"+suffix+".example.com"
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM oidc_client WHERE client_id IN ($1,$2)`, strictID, weakID)
		_, _ = pool.Exec(c, `DELETE FROM account WHERE id = $1`, attackerID)
	})
	for _, app := range []struct {
		id, host   string
		restricted bool
	}{{strictID, strictHost, true}, {weakID, weakHost, false}} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO oidc_client (client_id, display_name, redirect_uris, forward_auth_enabled, forward_auth_host, access_restricted)
			VALUES ($1, $1, ARRAY[$2], true, $3, $4)`, app.id, oidcop.ForwardAuthCallbackURI(app.host), app.host, app.restricted); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO oidc_client_manager (client_id, account_id) VALUES ($1, $2)`, weakID, attackerID); err != nil {
		t.Fatal(err)
	}
	rawPAT := "prohibitorum_pat_" + suffix
	if _, err := pool.Exec(ctx, `
		INSERT INTO personal_access_token (account_id, name, token_hash, token_hint, access)
		VALUES ($1, 'p', $2, 'hint', 'all_apps')`, attackerID, pat.HashToken(rawPAT)); err != nil {
		t.Fatal(err)
	}

	queries := db.New(pool)
	cfg := &configx.Config{OIDC: configx.OIDCConfig{Issuer: "https://idp.example.com"}, ForwardAuth: configx.ForwardAuthConfig{SessionTTL: time.Hour}}
	provider := oidcop.New(cfg, queries, kv.NewMemoryStore(), nil, nil, authn.NewRateLimiter(), nil, appaccess.NewService(queries))
	verify := func(host string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/prohibitorum/forward-auth/verify", nil)
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", host)
		req.Header.Set("X-Forwarded-Uri", "/secret")
		req.Header.Set(pat.HeaderName, rawPAT)
		rec := httptest.NewRecorder()
		provider.HandleForwardAuthVerify(rec, req)
		return rec
	}

	attacker := &db.Account{ID: attackerID, Username: "attacker-" + suffix, Role: "user"}
	admin := &db.Account{ID: attackerID, Username: "attacker-" + suffix, Role: "admin"}
	s := &Server{queries: queries}
	put := func(actor *db.Account, host string) *httptest.ResponseRecorder {
		body := `{"displayName":"Weak","host":"` + strings.ReplaceAll(host, "`", "\\u0060") + `"}`
		req := withClientID(httptest.NewRequest("PUT", "/api/prohibitorum/forward-auth-apps/"+weakID, strings.NewReader(body)), weakID)
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(authn.WithSession(req.Context(), &authn.Session{
			Account: actor,
			Data:    &authn.SessionData{SessionID: "sid", AccountID: attackerID},
		}))
		rr := httptest.NewRecorder()
		s.handleUpdateForwardAuthAppHTTP(rr, req)
		return rr
	}
	if rr := put(attacker, "Strict-"+suffix+".EXAMPLE.com"); rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "permission_denied") {
		t.Fatalf("manager moved the weak app's host: %d %s, want permission_denied", rr.Code, rr.Body.String())
	}
	for _, variant := range []struct{ host, code string }{
		{"Strict-" + suffix + ".EXAMPLE.com", "forward_auth_host_taken"},
		{strictHost + ".", "forward_auth_host_taken"},
		{strictHost + ":443", "invalid_forward_auth_host"},
		{"x.example.com`) || Host(`" + strictHost, "invalid_forward_auth_host"},
	} {
		if rr := put(admin, variant.host); rr.Code == http.StatusOK || !strings.Contains(rr.Body.String(), variant.code) {
			t.Fatalf("admin set the weak app's host to %q: %d %s, want %s", variant.host, rr.Code, rr.Body.String(), variant.code)
		}
	}
	var stored string
	if err := pool.QueryRow(ctx, `SELECT forward_auth_host FROM oidc_client WHERE client_id = $1`, weakID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != weakHost {
		t.Fatalf("weak app host = %q after refused updates, want %q", stored, weakHost)
	}

	// Every spelling a proxy may forward for the strict host reaches the
	// strict application, whose policy refuses the attacker.
	for _, host := range []string{strictHost, "STRICT-" + suffix + ".example.com", strictHost + ".", strictHost + ":443"} {
		if rec := verify(host); rec.Code != http.StatusForbidden {
			t.Fatalf("verify on %q: %d, want 403 from the strict app's policy", host, rec.Code)
		}
	}
	if rec := verify(weakHost); rec.Code != http.StatusOK {
		t.Fatalf("verify on the weak app's own host: %d, want 200", rec.Code)
	}
}
