package oidc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/db"
)

// startFALogin runs verify without a session on app.acme.io and returns the
// state it minted and the login-binding cookie it set.
func startFALogin(t *testing.T, p *Provider) (stateID string, binding *http.Cookie, verifier string) {
	t.Helper()
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faRequest("https", "app.acme.io", "/private", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("verify: %d", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == faBindingCookieName(true) {
			binding = c
		}
	}
	if binding == nil || !binding.HttpOnly || !binding.Secure || binding.Path != "/" || binding.Domain != "" || binding.MaxAge != 300 {
		t.Fatalf("login-binding cookie: %+v", binding)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	stateID = loc.Query().Get("state")
	raw, err := p.kv.Get(context.Background(), faStateKey(stateID))
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	var st faState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		t.Fatal(err)
	}
	if st.BrowserHash != faBindingHash(binding.Value) {
		t.Fatalf("state binds %q, want the cookie's digest", st.BrowserHash)
	}
	return stateID, binding, st.Verifier
}

func faCallbackCode(t *testing.T, p *Provider, verifier string) string {
	t.Helper()
	code, err := mintCode(context.Background(), p.kv, authCode{
		SessionID: liveSessionID, ClientID: "svc", AccountID: 42,
		RedirectURI:   ForwardAuthCallbackURI("app.acme.io"),
		CodeChallenge: pkceChallengeS256(verifier), CodeChallengeMethod: "S256",
	}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// PHB-179: the callback link carries the code and the state, but only the
// browser verify redirected can finish the sign-in with it.
func TestForwardAuthCallback_OnlyTheBrowserThatStartedTheLogin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cookie func(binding *http.Cookie) *http.Cookie
		ok     bool
	}{
		{"same browser", func(b *http.Cookie) *http.Cookie { return b }, true},
		{"no cookie", func(*http.Cookie) *http.Cookie { return nil }, false},
		{"another browser", func(b *http.Cookie) *http.Cookie {
			return &http.Cookie{Name: b.Name, Value: strings.Repeat("A", 43)}
		}, false},
		{"state value as cookie", nil, false},
		// A sibling host can set the unprefixed name for the parent domain;
		// an https login reads only the __Host- one.
		{"unprefixed name", func(b *http.Cookie) *http.Cookie {
			return &http.Cookie{Name: faBindingCookieName(false), Value: b.Value}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, store, ra := newFAProviderAudit(&fakeFAQueries{faClient: svcFAClient})
			p.cfg.ForwardAuth.SessionTTL = time.Hour
			stateID, binding, verifier := startFALogin(t, p)
			req := newFACallbackRequest("https", "app.acme.io", faCallbackCode(t, p, verifier), stateID)
			req.Header.Del("Cookie")
			if tc.cookie == nil {
				req.AddCookie(&http.Cookie{Name: binding.Name, Value: stateID})
			} else if c := tc.cookie(binding); c != nil {
				req.AddCookie(c)
			}
			rec := httptest.NewRecorder()
			p.HandleForwardAuthCallback(rec, req)
			if got := hasFACookie(rec, true) != ""; got != tc.ok {
				t.Fatalf("session cookie set = %v, want %v (status %d, Location %q)", got, tc.ok, rec.Code, rec.Header().Get("Location"))
			}
			if tc.ok {
				return
			}
			if _, err := store.Get(context.Background(), faStateKey(stateID)); err == nil {
				t.Fatal("a refused callback left its state usable")
			}
			var audited bool
			for _, r := range ra.records {
				audited = audited || r.Detail["reason"] == "browser_mismatch"
			}
			if !audited {
				t.Fatalf("no browser_mismatch audit: %+v", ra.records)
			}
		})
	}
}

// Logins started side by side in one browser share its binding cookie, so a
// later one does not strand an earlier one.
func TestForwardAuthVerify_ReusesTheBrowsersBindingCookie(t *testing.T) {
	p, _ := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	_, first, _ := startFALogin(t, p)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faRequest("https", "app.acme.io", "/other", first))
	var second *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == first.Name {
			second = c
		}
	}
	if second == nil || second.Value != first.Value {
		t.Fatalf("second login's binding cookie = %+v, want the first one's value again", second)
	}
}

// PHB-209: a forward-auth session ends with the Prohibitorum session it was
// minted from, and is dropped rather than renewed.
func TestForwardAuthVerify_RevokedSignInEndsTheSession(t *testing.T) {
	ctx := context.Background()
	q := &fakeFAQueries{faClient: svcFAClient, authorized: true, acct: db.Account{ID: 42, Username: "alice"}}
	p, store, ra := newFAProviderAudit(q)
	token, err := mintFASession(ctx, store, liveFASession(42, "svc"), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faRequest("https", "app.acme.io", "/", faCookie(true, token)))
	if rec.Code != http.StatusOK {
		t.Fatalf("before revocation: %d", rec.Code)
	}

	q.revokedSessions = map[string]bool{liveSessionID: true}
	rec = httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faRequest("https", "app.acme.io", "/", faCookie(true, token)))
	if rec.Code != http.StatusFound || rec.Header().Get("Remote-User") != "" {
		t.Fatalf("after revocation: %d Remote-User=%q, want a new login", rec.Code, rec.Header().Get("Remote-User"))
	}
	if _, err := store.Get(ctx, faSessionKey(token)); err == nil {
		t.Fatal("the revoked forward-auth session is still stored")
	}
	var audited bool
	for _, r := range ra.records {
		audited = audited || r.Detail["reason"] == "session_revoked"
	}
	if !audited {
		t.Fatalf("no session_revoked audit: %+v", ra.records)
	}

	// A lookup failure makes no decision: no identity, no deletion.
	q.revokedSessions = nil
	q.sessionErr = context.DeadlineExceeded
	token2, _ := mintFASession(ctx, store, liveFASession(42, "svc"), time.Hour)
	rec = httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faRequest("https", "app.acme.io", "/", faCookie(true, token2)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("session lookup failure: %d, want 503", rec.Code)
	}
	if _, err := store.Get(ctx, faSessionKey(token2)); err != nil {
		t.Fatal("a failed lookup deleted the session")
	}
}

// PHB-232: a session belongs to the application instance and host it was
// minted for; a client_id deleted and created again, or moved to another
// host, does not inherit it.
func TestForwardAuthVerify_SessionStaysWithItsApplicationInstanceAndHost(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		client db.GetForwardAuthClientByHostRow
		host   string
		ok     bool
	}{
		{"same instance and host", svcFAClient, "app.acme.io", true},
		{"recreated client_id", db.GetForwardAuthClientByHostRow{ClientID: "svc",
			CreatedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}}, "app.acme.io", false},
		{"another host", svcFAClient, "b.acme.io", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &fakeFAQueries{faClient: tc.client, authorized: true, acct: db.Account{ID: 42, Username: "alice"}}
			p, store := newFAProvider(q)
			token, err := mintFASession(ctx, store, liveFASession(42, "svc"), time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			p.HandleForwardAuthVerify(rec, faRequest("https", tc.host, "/", faCookie(true, token)))
			if got := rec.Code == http.StatusOK; got != tc.ok {
				t.Fatalf("verify %d Remote-User=%q, want allowed=%v", rec.Code, rec.Header().Get("Remote-User"), tc.ok)
			}
		})
	}
}

// A login minted no session for an application deleted after verify
// redirected.
func TestForwardAuthCallback_MintsForTheCurrentInstance(t *testing.T) {
	ctx := context.Background()
	created := time.Date(2026, 12, 1, 2, 3, 4, 567891000, time.UTC)
	q := &fakeFAQueries{faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc", CreatedAt: pgtype.Timestamptz{Time: created, Valid: true}}}
	p, store := newFAProvider(q)
	p.cfg.ForwardAuth.SessionTTL = time.Hour
	stateID, binding, verifier := startFALogin(t, p)
	req := newFACallbackRequest("https", "App.Acme.io", faCallbackCode(t, p, verifier), stateID)
	req.Header.Del("Cookie")
	req.AddCookie(binding)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec, req)
	tok := hasFACookie(rec, true)
	if tok == "" {
		t.Fatalf("callback: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	sess := loadFASession(ctx, store, tok)
	if sess == nil || sess.SessionID != liveSessionID || sess.ClientCreatedAt != created.UnixMicro() || sess.Host != "app.acme.io" {
		t.Fatalf("minted %+v", sess)
	}

	q.faClientErr = context.Canceled
	stateID, binding, verifier = startFALoginAfter(t, p, q)
	req = newFACallbackRequest("https", "app.acme.io", faCallbackCode(t, p, verifier), stateID)
	req.Header.Del("Cookie")
	req.AddCookie(binding)
	rec = httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec, req)
	if hasFACookie(rec, true) != "" {
		t.Fatal("minted a session for an application that is gone")
	}
}

// startFALoginAfter starts a login while the client still resolves, then lets
// the fake fail lookups as q.faClientErr says.
func startFALoginAfter(t *testing.T, p *Provider, q *fakeFAQueries) (string, *http.Cookie, string) {
	t.Helper()
	failing := q.faClientErr
	q.faClientErr = nil
	stateID, binding, verifier := startFALogin(t, p)
	q.faClientErr = failing
	return stateID, binding, verifier
}
