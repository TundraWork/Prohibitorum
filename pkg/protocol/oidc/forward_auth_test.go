package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/appaccess"
	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
)

func TestForwardAuth_PKCE_S256(t *testing.T) {
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got := pkceChallengeS256(verifier); got != want {
		t.Fatalf("pkceChallengeS256 = %q, want %q", got, want)
	}
	if !verifyPKCE(verifier, want) {
		t.Fatal("verifyPKCE should accept the matching verifier")
	}
	if verifyPKCE("wrong", want) {
		t.Fatal("verifyPKCE should reject a wrong verifier")
	}
}

func TestForwardAuth_Session_RoundTrip(t *testing.T) {
	ctx := context.Background()
	store := kv.NewMemoryStore()
	tok, err := mintFASession(ctx, store, liveFASession(42, "svc"), time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	got := loadFASession(ctx, store, tok)
	if got == nil || got.AccountID != 42 || got.ClientID != "svc" {
		t.Fatalf("load = %+v", got)
	}
	if loadFASession(ctx, store, "nonexistent") != nil {
		t.Fatal("missing token should load nil")
	}
}

func TestForwardAuth_State_SingleUse(t *testing.T) {
	ctx := context.Background()
	store := kv.NewMemoryStore()
	id, err := mintFAState(ctx, store, faState{BrowserHash: faBindingHash(testFABinding), BindingSecure: true, OriginalURL: "https://app.acme.io/foo", ClientID: "svc", Verifier: "v"}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	st := popFAState(ctx, store, id)
	if st == nil || st.OriginalURL != "https://app.acme.io/foo" {
		t.Fatalf("pop = %+v", st)
	}
	if popFAState(ctx, store, id) != nil {
		t.Fatal("state must be single-use")
	}
}

func TestForwardAuth_Cookie_HostOnly(t *testing.T) {
	c := faCookie(true, "tok")
	if c.Name != "__Host-"+forwardAuthCookieBase || !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" {
		t.Fatalf("secure cookie wrong: %+v", c)
	}
	if c2 := faCookie(false, "tok"); c2.Name != forwardAuthCookieBase || c2.Secure {
		t.Fatalf("insecure cookie wrong: %+v", c2)
	}
}

func TestForwardAuth_IdentityHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	writeIdentityHeaders(rec, "alice", "Alice A", "alice@example.com", []string{"admins", "staff"})
	h := rec.Header()
	if h.Get("Remote-User") != "alice" || h.Get("Remote-Name") != "Alice A" ||
		h.Get("Remote-Email") != "alice@example.com" || h.Get("Remote-Groups") != "admins,staff" {
		t.Fatalf("headers: %v", h)
	}
	if _, ok := h["Remote-Scopes"]; ok {
		t.Errorf("Remote-Scopes must not be emitted: %v", h)
	}
	// All four are emitted unconditionally (even empty) so Traefik overwrites
	// any client-supplied copy.
	rec2 := httptest.NewRecorder()
	writeIdentityHeaders(rec2, "bob", "Bob", "", nil)
	for _, k := range []string{"Remote-Email", "Remote-Groups"} {
		if _, ok := rec2.Header()[k]; !ok {
			t.Errorf("%s must be emitted even when empty", k)
		}
	}
}

// ---------------------------------------------------------------------------
// Fake querier for HandleForwardAuthVerify tests
// ---------------------------------------------------------------------------

// fakeFAQueries embeds db.Querier (panics on unimplemented) and overrides only
// the methods HandleForwardAuthVerify calls.
type fakeFAQueries struct {
	db.Querier
	// faClient is returned for any host lookup when faClientErr is nil.
	faClient    db.GetForwardAuthClientByHostRow
	faClientErr error
	// knownHost, when set, restricts GetForwardAuthClientByHost to that host.
	knownHost string
	// authorized and authzErr drive the injected live app-policy authorizer.
	authorized bool
	authzErr   error
	// acct is returned by GetAccountByID when acctErr is nil.
	acct    db.Account
	acctErr error
	// groups become exposed matching rule groups in the fake decision.
	groups []string
	// PAT lookup results for the PAT path.
	pat        db.PersonalAccessToken
	patErr     error
	patLookups int
	patTouches int
	// patGrants lists "patID/clientID" pairs PATGrantsApp reports as granted.
	patGrants   map[string]bool
	patGrantErr error
	// primaryEmail / primaryErr drive GetAccountPrimaryEmail.
	primaryEmail *string
	primaryErr   error
	// revokedSessions lists the Prohibitorum session IDs GetSession reports
	// as revoked; sessionErr fails every GetSession.
	revokedSessions map[string]bool
	sessionErr      error
	// Captured params for RegisterForwardAuthApp tests.
	insertParams   *db.InsertOIDCClientParams
	faConfigParams *db.SetForwardAuthConfigParams
}

func (f *fakeFAQueries) GetForwardAuthClientByHost(_ context.Context, host pgtype.Text) (db.GetForwardAuthClientByHostRow, error) {
	if f.faClientErr != nil {
		return db.GetForwardAuthClientByHostRow{}, f.faClientErr
	}
	if f.knownHost != "" && host.String != f.knownHost {
		return db.GetForwardAuthClientByHostRow{}, pgx.ErrNoRows
	}
	return f.faClient, nil
}

func (f *fakeFAQueries) GetSession(_ context.Context, id string) (db.Session, error) {
	if f.sessionErr != nil {
		return db.Session{}, f.sessionErr
	}
	if f.revokedSessions[id] {
		return db.Session{}, pgx.ErrNoRows
	}
	return db.Session{ID: id}, nil
}

func (f *fakeFAQueries) GetAccountByID(_ context.Context, _ int32) (db.Account, error) {
	if f.acctErr != nil {
		return db.Account{}, f.acctErr
	}
	return f.acct, nil
}

// GetAccountPrimaryEmail returns the fake's primary (or ErrNoRows when
// primaryErr set / none), standing in for the real query.
func (f *fakeFAQueries) GetAccountPrimaryEmail(_ context.Context, _ int32) (string, error) {
	if f.primaryEmail != nil {
		return *f.primaryEmail, nil
	}
	if f.primaryErr != nil {
		return "", f.primaryErr
	}
	return "", pgx.ErrNoRows
}

func (f *fakeFAQueries) GetPATByTokenHash(_ context.Context, _ []byte) (db.PersonalAccessToken, error) {
	f.patLookups++
	if f.patErr != nil {
		return db.PersonalAccessToken{}, f.patErr
	}
	return f.pat, nil
}

func (f *fakeFAQueries) PATGrantsApp(_ context.Context, arg db.PATGrantsAppParams) (bool, error) {
	if f.patGrantErr != nil {
		return false, f.patGrantErr
	}
	return f.patGrants[fmt.Sprintf("%d/%s", arg.PatID, arg.ClientID)], nil
}

func (f *fakeFAQueries) TouchPATLastUsed(_ context.Context, _ int32) error {
	f.patTouches++
	return nil
}

// Capture fields for RegisterForwardAuthApp tests.
func (f *fakeFAQueries) InsertOIDCClient(_ context.Context, p db.InsertOIDCClientParams) (db.OidcClient, error) {
	f.insertParams = &p
	return db.OidcClient{ClientID: p.ClientID, DisplayName: p.DisplayName}, nil
}

func (f *fakeFAQueries) SetForwardAuthConfig(_ context.Context, p db.SetForwardAuthConfigParams) error {
	f.faConfigParams = &p
	return nil
}

// newFAProvider builds a Provider for forward-auth tests backed by the given
// querier and a fresh memory KV, returning both so tests can pre-seed the KV.
func newFAProvider(q db.Querier) (*Provider, kv.Store) {
	store := kv.NewMemoryStore()
	fake, _ := q.(*fakeFAQueries)
	access := &fakeOIDCAuthorizer{evaluate: func(context.Context, int32, string) (appaccess.Decision, error) {
		if fake == nil {
			return appaccess.Decision{Allowed: true, Source: appaccess.SourceOpen}, nil
		}
		if fake.authzErr != nil {
			return appaccess.Decision{}, fake.authzErr
		}
		if !fake.authorized {
			return appaccess.Decision{Source: appaccess.SourceNoMatch}, nil
		}
		matches := make([]appaccess.GroupMatch, 0, len(fake.groups))
		for _, slug := range fake.groups {
			matches = append(matches, appaccess.GroupMatch{Slug: slug, Exposed: true, Matched: true})
		}
		return appaccess.Decision{Allowed: true, Source: appaccess.SourceRule, MatchingRuleGroups: matches}, nil
	}}
	p := &Provider{
		cfg:     &configx.Config{OIDC: configx.OIDCConfig{Issuer: testIssuer}, ForwardAuth: configx.ForwardAuthConfig{SessionTTL: time.Hour}},
		queries: q,
		kv:      store,
		audit:   &recordingAudit{},
		rl:      authn.NewRateLimiter(),
		access:  access,
	}
	return p, store
}

// faRequest builds a ForwardAuth request with the supplied X-Forwarded-* headers
// and an optional cookie.
func faRequest(proto, host, uri string, cookie *http.Cookie) *http.Request {
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Forwarded-Proto", proto)
	req.Header.Set("X-Forwarded-Host", host)
	req.Header.Set("X-Forwarded-Uri", uri)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	return req
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestForwardAuthVerify_UnknownHost_403(t *testing.T) {
	q := &fakeFAQueries{faClientErr: pgx.ErrNoRows}
	p, _ := newFAProvider(q)

	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faRequest("https", "nope.example", "/", nil))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("want 403, got %d", rec.Code)
	}
}

// TestForwardAuthVerify_PAT_Maintenance verifies the gateway maintenance check:
// a non-admin PAT owner is denied 503 while maintenance is on, an admin owner is
// exempt (200), and with maintenance off the non-admin is allowed (200).
func TestForwardAuthVerify_PAT_Maintenance(t *testing.T) {
	base := func(role string) *fakeFAQueries {
		return &fakeFAQueries{
			faClient:   db.GetForwardAuthClientByHostRow{ClientID: "svc", Disabled: false},
			authorized: true,
			pat:        db.PersonalAccessToken{ID: 1, AccountID: 7, Access: "all_apps"},
			acct:       db.Account{ID: 7, Username: "bob", Role: role},
		}
	}
	mkReq := func() *http.Request {
		r := faRequest("https", "app.acme.io", "/", nil)
		r.Header.Set("X-Prohibitorum-PAT", "prohibitorum_pat_demo")
		return r
	}
	on := func(context.Context) bool { return true }

	cases := []struct {
		name        string
		role        string
		maintenance func(context.Context) bool
		want        int
	}{
		{"non-admin blocked during maintenance", "user", on, http.StatusServiceUnavailable},
		{"admin exempt during maintenance", "admin", on, http.StatusOK},
		{"non-admin allowed when maintenance off", "user", nil, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := newFAProvider(base(tc.role))
			p.maintenance = tc.maintenance
			rec := httptest.NewRecorder()
			p.HandleForwardAuthVerify(rec, mkReq())
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestForwardAuthVerify_NoCookie_RedirectsToAuthorize(t *testing.T) {
	q := &fakeFAQueries{
		faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc", Disabled: false},
	}
	p, _ := newFAProvider(q)

	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faRequest("https", "app.acme.io", "/dashboard", nil))

	if rec.Code != http.StatusFound {
		t.Fatalf("want 302, got %d", rec.Code)
	}
	loc := rec.Result().Header.Get("Location")
	if !strings.Contains(loc, "/oauth/authorize?") {
		t.Fatalf("Location should contain /oauth/authorize, got %q", loc)
	}
	parsed, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("invalid Location URL: %v", err)
	}
	qs := parsed.Query()
	if qs.Get("client_id") != "svc" {
		t.Errorf("client_id: want svc, got %q", qs.Get("client_id"))
	}
	wantRedirect := "https://app.acme.io" + ForwardAuthPathPrefix + "/callback"
	if qs.Get("redirect_uri") != wantRedirect {
		t.Errorf("redirect_uri: want %q, got %q", wantRedirect, qs.Get("redirect_uri"))
	}
	if qs.Get("response_type") != "code" {
		t.Errorf("response_type: want code, got %q", qs.Get("response_type"))
	}
	if qs.Get("scope") != "openid email groups" {
		t.Errorf("scope: want 'openid email groups', got %q", qs.Get("scope"))
	}
	if qs.Get("code_challenge_method") != "S256" {
		t.Errorf("code_challenge_method: want S256, got %q", qs.Get("code_challenge_method"))
	}
	if qs.Get("code_challenge") == "" {
		t.Error("code_challenge must be non-empty")
	}
	if qs.Get("state") == "" {
		t.Error("state must be non-empty")
	}
}

func TestForwardAuthVerify_ValidCookie_200WithHeaders(t *testing.T) {
	ctx := context.Background()
	q := &fakeFAQueries{
		faClient:   db.GetForwardAuthClientByHostRow{ClientID: "svc", Disabled: false},
		authorized: true,
		acct: db.Account{
			ID:          42,
			Username:    "alice",
			DisplayName: "Alice",
		},
		groups: []string{"admins"},
	}
	p, store := newFAProvider(q)
	p.access = &fakeOIDCAuthorizer{byClient: map[string]appaccess.Decision{
		"svc": {
			Allowed:            true,
			Source:             appaccess.SourceManualAllow,
			ManualGroups:       []appaccess.GroupMatch{{Slug: "manual", Exposed: true}},
			MatchingRuleGroups: []appaccess.GroupMatch{{Slug: "admins", Exposed: true, Matched: true}},
		},
	}}

	// Pre-seed a forward-auth session in the provider's KV store.
	token, err := mintFASession(ctx, store, liveFASession(42, "svc"), time.Hour)
	if err != nil {
		t.Fatalf("mintFASession: %v", err)
	}
	cookie := faCookie(true, token)

	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faRequest("https", "app.acme.io", "/dashboard", cookie))

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	h := rec.Header()
	if h.Get("Remote-User") != "alice" {
		t.Errorf("Remote-User: want alice, got %q", h.Get("Remote-User"))
	}
	if h.Get("Remote-Groups") != "admins,manual" {
		t.Errorf("Remote-Groups: want admins,manual, got %q", h.Get("Remote-Groups"))
	}
}

func TestForwardAuthVerify_SessionUsesConfiguredRemoteUser(t *testing.T) {
	ctx := context.Background()
	primary := "alice@example.test"
	q := &fakeFAQueries{
		faClient:     db.GetForwardAuthClientByHostRow{ClientID: "svc", PrincipalSource: PrincipalSourceVerifiedEmail},
		authorized:   true,
		acct:         db.Account{ID: 42, Username: "alice"},
		primaryEmail: &primary,
	}
	p, store := newFAProvider(q)
	token, err := mintFASession(ctx, store, liveFASession(42, "svc"), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faRequest("https", "app.acme.io", "/dashboard", faCookie(true, token)))
	if rec.Code != http.StatusOK || rec.Header().Get("Remote-User") != "alice@example.test" {
		t.Fatalf("status=%d Remote-User=%q", rec.Code, rec.Header().Get("Remote-User"))
	}
}

func TestForwardAuthVerify_RevokedAccess_Redirects(t *testing.T) {
	ctx := context.Background()
	q := &fakeFAQueries{
		faClient:   db.GetForwardAuthClientByHostRow{ClientID: "svc", Disabled: false},
		authorized: false, // access revoked
		acct: db.Account{
			ID:       42,
			Username: "alice",
		},
	}
	p, store := newFAProvider(q)

	token, err := mintFASession(ctx, store, liveFASession(42, "svc"), time.Hour)
	if err != nil {
		t.Fatalf("mintFASession: %v", err)
	}
	cookie := faCookie(true, token)

	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faRequest("https", "app.acme.io", "/dashboard", cookie))

	if rec.Code != http.StatusFound {
		t.Fatalf("want 302, got %d", rec.Code)
	}
}

// TestForwardAuthVerify_ReturnURLStaysOnHost walks verify → callback and
// requires the address stored in the state, and the callback's final
// Location, to stay on the registered host whatever X-Forwarded-Proto says.
func TestForwardAuthVerify_ReturnURLStaysOnHost(t *testing.T) {
	cases := []struct {
		name, proto, uri, want string
	}{
		{"path and query kept", "https", "/dashboard?tab=1", "https://app.acme.io/dashboard?tab=1"},
		{"address in proto header", "https://evil.example/#", "/x", "https://app.acme.io/x"},
		// The callback runs on https only, so an http return would loop to login.
		{"http proto", "http", "/x", "https://app.acme.io/x"},
		// Browsers read both as a path on app.acme.io ("//evil.example/x"), not
		// as a network-path reference to evil.example: the authority already
		// ended at the "/" after the host.
		{"double slash", "https", "//evil.example/x", "https://app.acme.io//evil.example/x"},
		{"slash backslash", "https", `/\evil.example/x`, `https://app.acme.io/\evil.example/x`},
		// An absent header returns to the application's root; "" stands for
		// either spelling of it.
		{"no uri header", "https", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p, store := newFAProvider(&fakeFAQueries{faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"}})
			checkReturn := func(what, got string) {
				t.Helper()
				if tc.want != "" {
					if got != tc.want {
						t.Fatalf("%s = %q, want %q", what, got, tc.want)
					}
					return
				}
				u, err := url.Parse(got)
				if err != nil || u.Host != "app.acme.io" || (u.Path != "/" && u.Path != "") {
					t.Fatalf("%s = %q, want the root of app.acme.io", what, got)
				}
			}

			req := faRequest(tc.proto, "app.acme.io", tc.uri, nil)
			if tc.uri == "" {
				req.Header.Del("X-Forwarded-Uri")
			}
			rec := httptest.NewRecorder()
			p.HandleForwardAuthVerify(rec, req)
			if rec.Code != http.StatusFound {
				t.Fatalf("verify status = %d, want 302; body=%s", rec.Code, rec.Body.String())
			}
			authorize, err := url.Parse(rec.Header().Get("Location"))
			if err != nil {
				t.Fatalf("verify Location: %v", err)
			}
			stateID := authorize.Query().Get("state")
			raw, err := store.Get(ctx, faStateKey(stateID))
			if err != nil {
				t.Fatalf("state %q: %v", stateID, err)
			}
			var st faState
			if err := json.Unmarshal([]byte(raw), &st); err != nil {
				t.Fatalf("state payload: %v", err)
			}
			// Checked on its own: the callback's fallback also lands on
			// https://app.acme.io/, which would hide a wrong stored address.
			checkReturn("state OriginalURL", st.OriginalURL)

			code, err := mintCode(ctx, store, authCode{
				SessionID:           liveSessionID,
				ClientID:            "svc",
				AccountID:           42,
				RedirectURI:         ForwardAuthCallbackURI("app.acme.io"),
				CodeChallenge:       pkceChallengeS256(st.Verifier),
				CodeChallengeMethod: "S256",
			}, 5*time.Minute)
			if err != nil {
				t.Fatalf("mintCode: %v", err)
			}
			// The browser comes back with the login-binding cookie verify set.
			callback := newFACallbackRequest("https", "app.acme.io", code, stateID)
			callback.Header.Del("Cookie")
			for _, c := range rec.Result().Cookies() {
				callback.AddCookie(c)
			}
			rec = httptest.NewRecorder()
			p.HandleForwardAuthCallback(rec, callback)
			if rec.Code != http.StatusFound {
				t.Fatalf("callback status = %d, want 302; body=%s", rec.Code, rec.Body.String())
			}
			checkReturn("callback Location", rec.Header().Get("Location"))
		})
	}
}

// TestForwardAuthVerify_InvalidForwardedURI_400 requires verify to refuse an
// X-Forwarded-Uri that is not a path, before any state or login redirect.
func TestForwardAuthVerify_InvalidForwardedURI_400(t *testing.T) {
	for _, uri := range []string{
		".evil.example/phish",
		"@evil.example/phish",
		"https://evil.example/x",
		"*",
	} {
		t.Run(uri, func(t *testing.T) {
			p, store := newFAProvider(&fakeFAQueries{faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"}})
			rec := httptest.NewRecorder()
			p.HandleForwardAuthVerify(rec, faRequest("https", "app.acme.io", uri, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; Location=%q", rec.Code, rec.Header().Get("Location"))
			}
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Fatalf("Location = %q, want none", loc)
			}
			states, err := store.ScanEntries(context.Background(), faStateKey("*"), 0, 0)
			if err != nil || len(states.Entries) != 0 {
				t.Fatalf("states = %+v, err = %v; want none", states.Entries, err)
			}
		})
	}
}

// TestForwardAuthVerify_InvalidForwardedURI_IgnoredWithoutLogin requires the
// X-Forwarded-Uri check to stay on the login path: a PAT request and a request
// with a valid session cookie never use the header and keep their 200.
func TestForwardAuthVerify_InvalidForwardedURI_IgnoredWithoutLogin(t *testing.T) {
	ctx := context.Background()
	q := &fakeFAQueries{
		faClient:   db.GetForwardAuthClientByHostRow{ClientID: "svc"},
		authorized: true,
		acct:       db.Account{ID: 42, Username: "alice"},
		pat:        db.PersonalAccessToken{ID: 7, AccountID: 42, Access: "all_apps"},
	}
	p, store := newFAProvider(q)
	token, err := mintFASession(ctx, store, liveFASession(42, "svc"), time.Hour)
	if err != nil {
		t.Fatalf("mintFASession: %v", err)
	}
	patReq := faRequest("https", "app.acme.io", "@evil.example/phish", nil)
	patReq.Header.Set("X-Prohibitorum-PAT", "prohibitorum_pat_x")
	for name, req := range map[string]*http.Request{
		"pat":    patReq,
		"cookie": faRequest("https", "app.acme.io", "@evil.example/phish", faCookie(true, token)),
	} {
		rec := httptest.NewRecorder()
		p.HandleForwardAuthVerify(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Remote-User") != "alice" {
			t.Errorf("%s: status = %d, Remote-User = %q; want 200 alice", name, rec.Code, rec.Header().Get("Remote-User"))
		}
	}
}

// ---------------------------------------------------------------------------
// HandleForwardAuthCallback tests
// ---------------------------------------------------------------------------

// newFACallbackRequest builds a GET request to the callback URL on the protected
// domain with X-Forwarded-* headers set, from the browser holding
// testFABinding (the one verify redirected; see boundFAState).
func newFACallbackRequest(proto, host, code, stateID string) *http.Request {
	u := proto + "://" + host + ForwardAuthPathPrefix + "/callback?code=" + code + "&state=" + stateID
	req := httptest.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("X-Forwarded-Host", host)
	req.Header.Set("X-Forwarded-Proto", proto)
	req.AddCookie(&http.Cookie{Name: faBindingCookieName(proto == "https"), Value: testFABinding})
	return req
}

// testFABinding is the login-binding cookie of the browser the callback tests
// act as.
const testFABinding = "Zm9yd2FyZC1hdXRoLWxvZ2luLWJpbmRpbmctdGVzdDA"

// liveSessionID names a Prohibitorum session fakeFAQueries reports live.
const liveSessionID = "sid-live"

// liveFASession is a forward-auth session for the zero-time "svc"-style
// fixture client on app.acme.io, minted from a live Prohibitorum session.
func liveFASession(accountID int32, clientID string) faSession {
	return faSession{
		AccountID: accountID, ClientID: clientID, SessionID: liveSessionID,
		ClientCreatedAt: faClientInstance(db.GetForwardAuthClientByHostRow{}), Host: "app.acme.io",
	}
}

var svcFAClient = db.GetForwardAuthClientByHostRow{ClientID: "svc"}

// hasFACookie returns the value of the forward-auth cookie (with or without
// __Host- prefix) from rec, or "" if absent.
func hasFACookie(rec *httptest.ResponseRecorder, secure bool) string {
	name := faCookieName(secure)
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func TestForwardAuthCallback_Success(t *testing.T) {
	ctx := context.Background()
	p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	p.cfg.ForwardAuth.SessionTTL = time.Hour

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	stateID, err := mintFAState(ctx, store, faState{
		BrowserHash: faBindingHash(testFABinding), BindingSecure: true,
		OriginalURL: "https://app.acme.io/foo",
		ClientID:    "svc",
		Verifier:    verifier,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintFAState: %v", err)
	}
	code, err := mintCode(ctx, store, authCode{
		SessionID:           liveSessionID,
		ClientID:            "svc",
		AccountID:           42,
		RedirectURI:         "https://app.acme.io" + ForwardAuthPathPrefix + "/callback",
		CodeChallenge:       pkceChallengeS256(verifier),
		CodeChallengeMethod: "S256",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintCode: %v", err)
	}

	req := newFACallbackRequest("https", "app.acme.io", code, stateID)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status=%d want 302; body=%s", rec.Code, rec.Body.String())
	}
	loc, _ := rec.Result().Location()
	if loc == nil || loc.String() != "https://app.acme.io/foo" {
		t.Fatalf("location=%v", loc)
	}
	val := hasFACookie(rec, true)
	if val == "" {
		t.Fatal("forward-auth cookie not set")
	}
	sess := loadFASession(ctx, store, val)
	if sess == nil || sess.AccountID != 42 || sess.ClientID != "svc" {
		t.Fatalf("fa-session = %+v", sess)
	}
}

// A code issued to a personal access token is bound to that token; the gateway
// session it would mint is not, so the callback refuses it.
func TestForwardAuthCallback_RefusesPATCode(t *testing.T) {
	ctx := context.Background()
	p, store, ra := newFAProviderAudit(&fakeFAQueries{faClient: svcFAClient})
	spy := &faSessionSpy{Store: store}
	p.kv = spy
	store = spy
	p.cfg.ForwardAuth.SessionTTL = time.Hour

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	stateID, err := mintFAState(ctx, store, faState{
		BrowserHash: faBindingHash(testFABinding), BindingSecure: true,
		OriginalURL: "https://app.acme.io/foo",
		ClientID:    "svc",
		Verifier:    verifier,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintFAState: %v", err)
	}
	code, err := mintCode(ctx, store, authCode{
		SessionID:           liveSessionID,
		ClientID:            "svc",
		AccountID:           42,
		PATID:               91,
		RedirectURI:         "https://app.acme.io" + ForwardAuthPathPrefix + "/callback",
		CodeChallenge:       pkceChallengeS256(verifier),
		CodeChallengeMethod: "S256",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintCode: %v", err)
	}

	rec := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec, newFACallbackRequest("https", "app.acme.io", code, stateID))

	loc, _ := rec.Result().Location()
	if rec.Code != http.StatusFound || loc == nil || !strings.Contains(loc.Path, "/error") {
		t.Fatalf("want a redirect to the error page, got %d %v", rec.Code, loc)
	}
	if rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("a refused code set a cookie: %q", rec.Header().Get("Set-Cookie"))
	}
	if len(spy.sessions) != 0 {
		t.Fatalf("a forward-auth session was minted: %v", spy.sessions)
	}
	var found bool
	for _, r := range ra.records {
		if r.Detail["reason"] == "pat_code" {
			found = true
			if r.AccountID == nil || *r.AccountID != 42 || r.Detail["pat_id"] != int32(91) {
				t.Fatalf("pat_code record names account %v, detail %v", r.AccountID, r.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("no pat_code record: %+v", ra.records)
	}
}

// faSessionSpy records the forward-auth sessions written through it.
type faSessionSpy struct {
	kv.Store
	sessions []string
}

func (s *faSessionSpy) SetEx(ctx context.Context, key, value string, ttl time.Duration) error {
	if strings.HasPrefix(key, faSessionKey("")) {
		s.sessions = append(s.sessions, key)
	}
	return s.Store.SetEx(ctx, key, value, ttl)
}

// TestForwardAuthCallback_OffHostOriginalURL_RedirectsToHostRoot covers a state
// whose address leaves the callback's host (one minted before verify rebuilt
// it): the login completes and the browser lands on the host's root instead.
func TestForwardAuthCallback_OffHostOriginalURL_RedirectsToHostRoot(t *testing.T) {
	for _, original := range []string{
		"https://app.acme.io.evil.example/phish",
		"https://app.acme.io@evil.example/phish",
		"https://evil.example/#://app.acme.io/x",
		"javascript://app.acme.io/%0aalert(1)",
		// Go cannot parse it; a browser decodes the host to app.acme.io.evil.example.
		"https://app.acme.io%2eevil.example/x",
		// The right host, but with userinfo.
		"https://x@app.acme.io/#://app.acme.io/x",
		// The right host over http, where the Secure session cookie is never sent.
		"http://app.acme.io/x",
	} {
		t.Run(original, func(t *testing.T) {
			ctx := context.Background()
			p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
			verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
			stateID, err := mintFAState(ctx, store, faState{BrowserHash: faBindingHash(testFABinding), BindingSecure: true, OriginalURL: original, ClientID: "svc", Verifier: verifier}, 5*time.Minute)
			if err != nil {
				t.Fatalf("mintFAState: %v", err)
			}
			code, err := mintCode(ctx, store, authCode{
				SessionID:           liveSessionID,
				ClientID:            "svc",
				AccountID:           42,
				RedirectURI:         ForwardAuthCallbackURI("app.acme.io"),
				CodeChallenge:       pkceChallengeS256(verifier),
				CodeChallengeMethod: "S256",
			}, 5*time.Minute)
			if err != nil {
				t.Fatalf("mintCode: %v", err)
			}
			rec := httptest.NewRecorder()
			p.HandleForwardAuthCallback(rec, newFACallbackRequest("https", "app.acme.io", code, stateID))
			if rec.Code != http.StatusFound {
				t.Fatalf("status = %d, want 302; body=%s", rec.Code, rec.Body.String())
			}
			if loc := rec.Header().Get("Location"); loc != "https://app.acme.io/" {
				t.Fatalf("Location = %q, want https://app.acme.io/", loc)
			}
			if hasFACookie(rec, true) == "" {
				t.Fatal("forward-auth cookie not set")
			}
		})
	}
}

// TestForwardAuthCallback_ProxyRewritesHost_KeepsOriginalURL covers a proxy
// that does not pass the Host header on: the callback's host is the
// forwarded one, so the original page is kept rather than the root.
func TestForwardAuthCallback_ProxyRewritesHost_KeepsOriginalURL(t *testing.T) {
	ctx := context.Background()
	p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	stateID, err := mintFAState(ctx, store, faState{BrowserHash: faBindingHash(testFABinding), BindingSecure: true, OriginalURL: "https://app.acme.io/foo", ClientID: "svc", Verifier: verifier}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintFAState: %v", err)
	}
	code, err := mintCode(ctx, store, authCode{
		SessionID:           liveSessionID,
		ClientID:            "svc",
		AccountID:           42,
		RedirectURI:         ForwardAuthCallbackURI("app.acme.io"),
		CodeChallenge:       pkceChallengeS256(verifier),
		CodeChallengeMethod: "S256",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintCode: %v", err)
	}
	req := newFACallbackRequest("https", "app.acme.io", code, stateID)
	req.Host = "prohibitorum.internal:8080"
	rec := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec, req)
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusFound || loc != "https://app.acme.io/foo" {
		t.Fatalf("status = %d, Location = %q; want 302 https://app.acme.io/foo", rec.Code, loc)
	}
}

func TestForwardAuthCallback_PKCEMismatch_Rejected(t *testing.T) {
	ctx := context.Background()
	p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	p.cfg.ForwardAuth.SessionTTL = time.Hour

	// state.Verifier="wrong" but code carries challenge for "right"
	stateID, err := mintFAState(ctx, store, faState{
		BrowserHash: faBindingHash(testFABinding), BindingSecure: true,
		OriginalURL: "https://app.acme.io/foo",
		ClientID:    "svc",
		Verifier:    "wrong-verifier",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintFAState: %v", err)
	}
	code, err := mintCode(ctx, store, authCode{
		SessionID:           liveSessionID,
		ClientID:            "svc",
		AccountID:           42,
		RedirectURI:         "https://app.acme.io" + ForwardAuthPathPrefix + "/callback",
		CodeChallenge:       pkceChallengeS256("right-verifier"),
		CodeChallengeMethod: "S256",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintCode: %v", err)
	}

	req := newFACallbackRequest("https", "app.acme.io", code, stateID)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec, req)

	// Should redirect to error page, not OriginalURL
	loc, _ := rec.Result().Location()
	if loc != nil && loc.String() == "https://app.acme.io/foo" {
		t.Fatal("PKCE mismatch must NOT redirect to OriginalURL")
	}
	if hasFACookie(rec, true) != "" {
		t.Fatal("PKCE mismatch must not set fa cookie")
	}
}

func TestForwardAuthCallback_ClientMismatch_Rejected(t *testing.T) {
	ctx := context.Background()
	p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	p.cfg.ForwardAuth.SessionTTL = time.Hour

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	// state says client "svc" but code carries "other-client"
	stateID, err := mintFAState(ctx, store, faState{
		BrowserHash: faBindingHash(testFABinding), BindingSecure: true,
		OriginalURL: "https://app.acme.io/foo",
		ClientID:    "svc",
		Verifier:    verifier,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintFAState: %v", err)
	}
	code, err := mintCode(ctx, store, authCode{
		SessionID:           liveSessionID,
		ClientID:            "other-client",
		AccountID:           42,
		RedirectURI:         "https://app.acme.io" + ForwardAuthPathPrefix + "/callback",
		CodeChallenge:       pkceChallengeS256(verifier),
		CodeChallengeMethod: "S256",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintCode: %v", err)
	}

	req := newFACallbackRequest("https", "app.acme.io", code, stateID)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec, req)

	loc, _ := rec.Result().Location()
	if loc != nil && loc.String() == "https://app.acme.io/foo" {
		t.Fatal("client mismatch must NOT redirect to OriginalURL")
	}
	if hasFACookie(rec, true) != "" {
		t.Fatal("client mismatch must not set fa cookie")
	}
}

func TestForwardAuthCallback_RedirectURIMismatch_Rejected(t *testing.T) {
	ctx := context.Background()
	p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	p.cfg.ForwardAuth.SessionTTL = time.Hour

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	stateID, err := mintFAState(ctx, store, faState{
		BrowserHash: faBindingHash(testFABinding), BindingSecure: true,
		OriginalURL: "https://app.acme.io/foo",
		ClientID:    "svc",
		Verifier:    verifier,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintFAState: %v", err)
	}
	// RedirectURI points to a different host
	code, err := mintCode(ctx, store, authCode{
		SessionID:           liveSessionID,
		ClientID:            "svc",
		AccountID:           42,
		RedirectURI:         "https://evil.example.com" + ForwardAuthPathPrefix + "/callback",
		CodeChallenge:       pkceChallengeS256(verifier),
		CodeChallengeMethod: "S256",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintCode: %v", err)
	}

	req := newFACallbackRequest("https", "app.acme.io", code, stateID)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec, req)

	loc, _ := rec.Result().Location()
	if loc != nil && loc.String() == "https://app.acme.io/foo" {
		t.Fatal("redirect_uri mismatch must NOT redirect to OriginalURL")
	}
	if hasFACookie(rec, true) != "" {
		t.Fatal("redirect_uri mismatch must not set fa cookie")
	}
}

func TestForwardAuthCallback_UsedState_Rejected(t *testing.T) {
	ctx := context.Background()
	p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	p.cfg.ForwardAuth.SessionTTL = time.Hour

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	stateID, err := mintFAState(ctx, store, faState{
		BrowserHash: faBindingHash(testFABinding), BindingSecure: true,
		OriginalURL: "https://app.acme.io/foo",
		ClientID:    "svc",
		Verifier:    verifier,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintFAState: %v", err)
	}
	// Consume the state once (simulating a completed or replayed flow)
	popFAState(ctx, store, stateID)

	code, err := mintCode(ctx, store, authCode{
		SessionID:           liveSessionID,
		ClientID:            "svc",
		AccountID:           42,
		RedirectURI:         "https://app.acme.io" + ForwardAuthPathPrefix + "/callback",
		CodeChallenge:       pkceChallengeS256(verifier),
		CodeChallengeMethod: "S256",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintCode: %v", err)
	}

	req := newFACallbackRequest("https", "app.acme.io", code, stateID)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec, req)

	loc, _ := rec.Result().Location()
	if loc != nil && loc.String() == "https://app.acme.io/foo" {
		t.Fatal("used state must NOT redirect to OriginalURL")
	}
	if hasFACookie(rec, true) != "" {
		t.Fatal("used state must not set fa cookie")
	}
}

func TestForwardAuthCallback_UsedCode_Rejected(t *testing.T) {
	ctx := context.Background()
	p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	p.cfg.ForwardAuth.SessionTTL = time.Hour

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"

	mintAndConsume := func() (string, string) {
		stateID, err := mintFAState(ctx, store, faState{
			BrowserHash: faBindingHash(testFABinding), BindingSecure: true,
			OriginalURL: "https://app.acme.io/foo",
			ClientID:    "svc",
			Verifier:    verifier,
		}, 5*time.Minute)
		if err != nil {
			t.Fatalf("mintFAState: %v", err)
		}
		code, err := mintCode(ctx, store, authCode{
			SessionID:           liveSessionID,
			ClientID:            "svc",
			AccountID:           42,
			RedirectURI:         "https://app.acme.io" + ForwardAuthPathPrefix + "/callback",
			CodeChallenge:       pkceChallengeS256(verifier),
			CodeChallengeMethod: "S256",
		}, 5*time.Minute)
		if err != nil {
			t.Fatalf("mintCode: %v", err)
		}
		return stateID, code
	}

	// First call: succeeds and consumes both state + code
	stateID1, code1 := mintAndConsume()
	rec1 := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec1, newFACallbackRequest("https", "app.acme.io", code1, stateID1))
	if rec1.Code != http.StatusFound {
		t.Fatalf("first call should succeed, got %d", rec1.Code)
	}

	// Second call: same code, fresh state — consumeCode must reject the used code
	stateID2, _ := mintFAState(ctx, store, faState{
		BrowserHash: faBindingHash(testFABinding), BindingSecure: true,
		OriginalURL: "https://app.acme.io/foo",
		ClientID:    "svc",
		Verifier:    verifier,
	}, 5*time.Minute)
	rec2 := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec2, newFACallbackRequest("https", "app.acme.io", code1, stateID2))

	loc, _ := rec2.Result().Location()
	if loc != nil && loc.String() == "https://app.acme.io/foo" {
		t.Fatal("used code must NOT redirect to OriginalURL")
	}
	if hasFACookie(rec2, true) != "" {
		t.Fatal("used code must not set fa cookie")
	}
}

func TestForwardAuthCallback_MissingCode_Rejected(t *testing.T) {
	ctx := context.Background()
	p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	p.cfg.ForwardAuth.SessionTTL = time.Hour

	stateID, err := mintFAState(ctx, store, faState{
		BrowserHash: faBindingHash(testFABinding), BindingSecure: true,
		OriginalURL: "https://app.acme.io/foo",
		ClientID:    "svc",
		Verifier:    "v",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintFAState: %v", err)
	}

	// No code parameter
	req := newFACallbackRequest("https", "app.acme.io", "", stateID)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec, req)

	loc, _ := rec.Result().Location()
	if loc != nil && loc.String() == "https://app.acme.io/foo" {
		t.Fatal("missing code must NOT redirect to OriginalURL")
	}
	if hasFACookie(rec, true) != "" {
		t.Fatal("missing code must not set fa cookie")
	}
}

func TestForwardAuthCallback_MissingState_Rejected(t *testing.T) {
	ctx := context.Background()
	p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	p.cfg.ForwardAuth.SessionTTL = time.Hour

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	code, err := mintCode(ctx, store, authCode{
		SessionID:           liveSessionID,
		ClientID:            "svc",
		AccountID:           42,
		RedirectURI:         "https://app.acme.io" + ForwardAuthPathPrefix + "/callback",
		CodeChallenge:       pkceChallengeS256(verifier),
		CodeChallengeMethod: "S256",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mintCode: %v", err)
	}

	// No state parameter
	req := newFACallbackRequest("https", "app.acme.io", code, "")
	rec := httptest.NewRecorder()
	p.HandleForwardAuthCallback(rec, req)

	loc, _ := rec.Result().Location()
	if loc != nil && loc.String() == "https://app.acme.io/foo" {
		t.Fatal("missing state must NOT redirect to OriginalURL")
	}
	if hasFACookie(rec, true) != "" {
		t.Fatal("missing state must not set fa cookie")
	}
}

func TestRegisterForwardAuthApp_BuildsPublicPKCEClient(t *testing.T) {
	f := &fakeFAQueries{faClient: svcFAClient}
	client, err := RegisterForwardAuthApp(context.Background(), f, "fa-client", "app.example.test", "App")
	if err != nil {
		t.Fatalf("RegisterForwardAuthApp: %v", err)
	}
	if f.insertParams == nil || f.faConfigParams == nil {
		t.Fatal("expected InsertOIDCClient and SetForwardAuthConfig to be called")
	}
	if got := f.insertParams.ClientAuthMethod; got != "none" {
		t.Errorf("client_auth_method = %q, want \"none\" (public)", got)
	}
	if f.insertParams.RequireConsent {
		t.Error("require_consent must be false")
	}
	wantURI := "https://app.example.test/.prohibitorum-forward-auth/callback"
	if len(f.insertParams.RedirectUris) != 1 || f.insertParams.RedirectUris[0] != wantURI {
		t.Errorf("redirect_uris = %v, want [%q]", f.insertParams.RedirectUris, wantURI)
	}
	if !f.faConfigParams.ForwardAuthEnabled {
		t.Error("forward_auth_enabled must be true")
	}
	if f.faConfigParams.ForwardAuthHost.String != "app.example.test" {
		t.Errorf("forward_auth_host = %q", f.faConfigParams.ForwardAuthHost.String)
	}
	if client.PrincipalSource != PrincipalSourceUsername {
		t.Errorf("principal_source = %q, want username", client.PrincipalSource)
	}
	wantScopes := []string{"openid", "email", "groups"}
	if !slices.Equal(f.insertParams.AllowedScopes, wantScopes) {
		t.Errorf("allowed_scopes = %v, want %v", f.insertParams.AllowedScopes, wantScopes)
	}
}

// ---------------------------------------------------------------------------
// HandleForwardAuthSignOut + ValidatedForwardAuthReturnURL tests
// ---------------------------------------------------------------------------

func TestHandleForwardAuthSignOut_ClearsSessionAndRedirects(t *testing.T) {
	p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	// Seed a per-domain session keyed by the cookie token.
	const tok = "tok-123"
	if err := store.SetEx(context.Background(), faSessionKey(tok), `{"account_id":1,"client_id":"fa"}`, time.Hour); err != nil {
		t.Fatalf("seed: %v", err)
	}
	req := faRequest("https", "app.example.test", "/", &http.Cookie{Name: faCookieName(true), Value: tok})
	rec := httptest.NewRecorder()
	p.HandleForwardAuthSignOut(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, testIssuer+"/api/prohibitorum/forward-auth/sso-logout?") {
		t.Errorf("Location = %q, want sso-logout on issuer", loc)
	}
	if !strings.Contains(loc, "rd=https%3A%2F%2Fapp.example.test%2F") {
		t.Errorf("Location missing rd=app host: %q", loc)
	}
	// KV session is gone.
	if v, _ := store.Get(context.Background(), faSessionKey(tok)); v != "" {
		t.Error("expected fa:session to be deleted")
	}
	// Cookie cleared (MaxAge<0).
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == faCookieName(true) && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Error("expected cleared forward-auth cookie")
	}
}

// Only a sign-out the app's own page starts as a page navigation, with a live
// app session, carries a sign-out pass to sso-logout; the pass names the
// session's account and is good for one use.
func TestHandleForwardAuthSignOut_SignOutPass(t *testing.T) {
	cases := []struct {
		name     string
		site     string // Sec-Fetch-Site, Sec-Fetch-Mode, Sec-Fetch-Dest; "" leaves it out
		mode     string
		dest     string
		purpose  string // Sec-Purpose
		session  bool
		wantPass bool
	}{
		{"app page", "same-origin", "navigate", "document", "", true, true},
		{"link on another site", "cross-site", "navigate", "document", "", true, false},
		{"sibling subdomain", "same-site", "navigate", "document", "", true, false},
		{"address bar, mail or chat link", "none", "navigate", "document", "", true, false},
		{"older browser", "", "", "", "", true, false},
		{"app session expired", "same-origin", "navigate", "document", "", false, false},
		{"image on an app page", "same-origin", "no-cors", "image", "", true, false},
		{"iframe on an app page", "same-origin", "navigate", "iframe", "", true, false},
		{"browser prefetch", "same-origin", "navigate", "document", "prefetch", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
			if c.session {
				if err := store.SetEx(ctx, faSessionKey("tok-1"), `{"account_id":7,"client_id":"fa"}`, time.Hour); err != nil {
					t.Fatalf("seed: %v", err)
				}
			}
			req := faRequest("https", "app.example.test", "/", &http.Cookie{Name: faCookieName(true), Value: "tok-1"})
			for name, v := range map[string]string{
				"Sec-Fetch-Site": c.site,
				"Sec-Fetch-Mode": c.mode,
				"Sec-Fetch-Dest": c.dest,
				"Sec-Purpose":    c.purpose,
			} {
				if v != "" {
					req.Header.Set(name, v)
				}
			}
			rec := httptest.NewRecorder()
			p.HandleForwardAuthSignOut(rec, req)

			if rec.Code != http.StatusFound {
				t.Fatalf("status = %d, want 302", rec.Code)
			}
			loc := rec.Header().Get("Location")
			if !strings.HasPrefix(loc, testIssuer+"/api/prohibitorum/forward-auth/sso-logout?") {
				t.Fatalf("Location = %q, want sso-logout on issuer", loc)
			}
			u, err := url.Parse(loc)
			if err != nil {
				t.Fatalf("parse Location: %v", err)
			}
			if rd := u.Query().Get("rd"); rd != "https://app.example.test/" {
				t.Errorf("rd = %q, want https://app.example.test/", rd)
			}
			if v, _ := store.Get(ctx, faSessionKey("tok-1")); v != "" {
				t.Error("app session still in KV")
			}
			if !faCookieCleared(rec) {
				t.Error("expected cleared forward-auth cookie")
			}
			pass := u.Query().Get("token")
			if !c.wantPass {
				if pass != "" {
					t.Errorf("Location carries token %q, want none", pass)
				}
				return
			}
			if pass == "" {
				t.Fatalf("Location = %q, want a token", loc)
			}
			if id, ok := p.ConsumeForwardAuthSignOut(ctx, pass); !ok || id != 7 {
				t.Errorf("ConsumeForwardAuthSignOut = (%d, %v), want (7, true)", id, ok)
			}
			if _, ok := p.ConsumeForwardAuthSignOut(ctx, pass); ok {
				t.Error("second ConsumeForwardAuthSignOut ok, want the pass used up")
			}
		})
	}
}

// signOutPassStore fails every write of a sign-out pass.
type signOutPassStore struct {
	kv.Store
}

func (s signOutPassStore) SetEx(ctx context.Context, key, value string, ttl time.Duration) error {
	if strings.HasPrefix(key, "fa:signout:") {
		return errors.New("kv down")
	}
	return s.Store.SetEx(ctx, key, value, ttl)
}

// A pass that cannot be stored costs the user a confirmation, never the
// sign-out: the app session still ends and the redirect still happens.
func TestHandleForwardAuthSignOut_PassStoreFailure(t *testing.T) {
	ctx := context.Background()
	p, store := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	if err := store.SetEx(ctx, faSessionKey("tok-1"), `{"account_id":7,"client_id":"fa"}`, time.Hour); err != nil {
		t.Fatalf("seed: %v", err)
	}
	p.kv = signOutPassStore{Store: store}
	req := faRequest("https", "app.example.test", "/", &http.Cookie{Name: faCookieName(true), Value: "tok-1"})
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	p.HandleForwardAuthSignOut(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	want := testIssuer + "/api/prohibitorum/forward-auth/sso-logout?rd=https%3A%2F%2Fapp.example.test%2F"
	if loc := rec.Header().Get("Location"); loc != want {
		t.Errorf("Location = %q, want %q", loc, want)
	}
	if v, _ := store.Get(ctx, faSessionKey("tok-1")); v != "" {
		t.Error("app session still in KV")
	}
	if !faCookieCleared(rec) {
		t.Error("expected cleared forward-auth cookie")
	}
}

func faCookieCleared(rec *httptest.ResponseRecorder) bool {
	for _, c := range rec.Result().Cookies() {
		if c.Name == faCookieName(true) && c.MaxAge < 0 {
			return true
		}
	}
	return false
}

func TestConsumeForwardAuthSignOut_UnknownToken(t *testing.T) {
	p, _ := newFAProvider(&fakeFAQueries{faClient: svcFAClient})
	for _, token := range []string{"", "never-issued"} {
		if _, ok := p.ConsumeForwardAuthSignOut(context.Background(), token); ok {
			t.Errorf("ConsumeForwardAuthSignOut(%q) ok, want false", token)
		}
	}
}

func TestValidatedForwardAuthReturnURL(t *testing.T) {
	q := &fakeFAQueries{knownHost: "app.example.test"}
	cases := []struct {
		name string
		rd   string
		want bool
	}{
		{"registered host", "https://app.example.test/foo", true},
		{"unregistered host", "https://evil.example.com/", false},
		{"empty", "", false},
		{"non-http scheme", "javascript:alert(1)", false},
		{"garbage", "://nope", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := ValidatedForwardAuthReturnURL(context.Background(), q, c.rd)
			if ok != c.want {
				t.Fatalf("ok = %v, want %v (rd=%q)", ok, c.want, c.rd)
			}
			if ok && got != c.rd {
				t.Errorf("dest = %q, want %q", got, c.rd)
			}
		})
	}
}

func TestValidatedForwardAuthReturnURL_RejectsDisabledHost(t *testing.T) {
	q := &fakeFAQueries{
		knownHost: "app.example.test",
		faClient:  db.GetForwardAuthClientByHostRow{ClientID: "fa", Disabled: true},
	}
	if _, ok := ValidatedForwardAuthReturnURL(context.Background(), q, "https://app.example.test/"); ok {
		t.Error("expected a disabled forward-auth host to be rejected")
	}
}

// ---------------------------------------------------------------------------
// HandleForwardAuthVerify — PAT (X-Prohibitorum-PAT) path
// ---------------------------------------------------------------------------

// faPATRequest builds a ForwardAuth request carrying X-Prohibitorum-PAT
// PAT and (optionally) a cookie, to assert PAT precedence.
func faPATRequest(host, raw string, cookie *http.Cookie) *http.Request {
	req := faRequest("https", host, "/api", cookie)
	req.Header.Set("X-Prohibitorum-PAT", raw)
	return req
}

func TestForwardAuthVerify_PAT_GrantedApp_200(t *testing.T) {
	q := &fakeFAQueries{
		faClient:   db.GetForwardAuthClientByHostRow{ClientID: "svc"},
		authorized: true,
		acct:       db.Account{ID: 42, Username: "alice", DisplayName: "Alice"},
		groups:     []string{"staff"},
		pat:        db.PersonalAccessToken{ID: 7, AccountID: 42, Access: "selected_apps"},
		patGrants:  map[string]bool{"7/svc": true},
	}
	p, _ := newFAProvider(q)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_x", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Remote-User") == "" {
		t.Fatalf("code=%d user=%q", rec.Code, rec.Header().Get("Remote-User"))
	}
	if _, ok := rec.Header()["Remote-Scopes"]; ok {
		t.Errorf("Remote-Scopes must not be emitted")
	}
}

func TestForwardAuthVerify_PATUnavailablePrincipalFailsWithoutIdentityHeadersOrTouch(t *testing.T) {
	q := &fakeFAQueries{
		faClient:   db.GetForwardAuthClientByHostRow{ClientID: "svc", PrincipalSource: PrincipalSourceVerifiedEmail},
		authorized: true,
		acct:       db.Account{ID: 42, Username: "alice"},
		pat:        db.PersonalAccessToken{ID: 7, AccountID: 42, Access: "all_apps"},
		primaryErr: pgx.ErrNoRows,
	}
	p, _ := newFAProvider(q)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_x", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	for _, name := range []string{"Remote-User", "Remote-Name", "Remote-Email", "Remote-Groups"} {
		if _, present := rec.Header()[name]; present {
			t.Errorf("%s was emitted on failed projection", name)
		}
	}
	if q.patTouches != 0 {
		t.Fatalf("PAT last-used touched before principal resolution: %d", q.patTouches)
	}
}

// Every level above selected_apps reaches any application the owner can use,
// without consulting the token's application list.
func TestForwardAuthVerify_PAT_AllAccessLevels_200(t *testing.T) {
	for _, access := range []string{"all_apps", "full", "sudo"} {
		q := &fakeFAQueries{
			faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"}, authorized: true,
			acct: db.Account{ID: 42, Username: "alice"},
			pat:  db.PersonalAccessToken{ID: 7, AccountID: 42, Access: access},
		}
		p, _ := newFAProvider(q)
		rec := httptest.NewRecorder()
		p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_x", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: code=%d", access, rec.Code)
		}
		if _, ok := rec.Header()["Remote-Scopes"]; ok {
			t.Errorf("%s: Remote-Scopes must not be emitted", access)
		}
	}
}

func TestForwardAuthVerify_PAT_NotGrantedApp_403(t *testing.T) {
	q := &fakeFAQueries{
		faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"}, authorized: true,
		acct:      db.Account{ID: 42, Username: "alice"},
		pat:       db.PersonalAccessToken{ID: 7, AccountID: 42, Access: "selected_apps"},
		patGrants: map[string]bool{"7/other": true},
	}
	p, _ := newFAProvider(q)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_x", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("want 403, got %d", rec.Code)
	}
}

// A failed grant lookup is not a refusal: answer 503 and audit nothing.
func TestForwardAuthVerify_PAT_GrantLookupFailure_503(t *testing.T) {
	q := &fakeFAQueries{
		faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"}, authorized: true,
		acct:        db.Account{ID: 42, Username: "alice"},
		pat:         db.PersonalAccessToken{ID: 7, AccountID: 42, Access: "selected_apps"},
		patGrantErr: context.DeadlineExceeded,
	}
	p, _, ra := newFAProviderAudit(q)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_x", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", rec.Code)
	}
	for _, r := range ra.records {
		if r.Detail["reason"] == "pat_app_not_granted" {
			t.Errorf("unexpected pat_app_not_granted audit record")
		}
	}
}

func TestForwardAuthVerify_PAT_Invalid_401(t *testing.T) {
	q := &fakeFAQueries{
		faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"},
		patErr:   pgx.ErrNoRows,
	}
	p, _ := newFAProvider(q)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_bad", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", rec.Code)
	}
}

// A database failure is not an invalid token: the client should keep it.
func TestForwardAuthVerify_PAT_LookupFailure_503(t *testing.T) {
	for name, q := range map[string]*fakeFAQueries{
		"token": {faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"}, patErr: context.DeadlineExceeded},
		"owner": {faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"}, pat: db.PersonalAccessToken{ID: 7, AccountID: 42}, acctErr: context.DeadlineExceeded},
	} {
		p, _ := newFAProvider(q)
		rec := httptest.NewRecorder()
		p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_x", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: want 503, got %d", name, rec.Code)
		}
	}
}

func TestForwardAuthVerify_PAT_DisabledOwner_401(t *testing.T) {
	q := &fakeFAQueries{
		faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"},
		acct:     db.Account{ID: 42, Disabled: true},
		pat:      db.PersonalAccessToken{ID: 7, AccountID: 42},
	}
	p, _ := newFAProvider(q)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_x", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", rec.Code)
	}
}

func TestForwardAuthVerify_PAT_RBACDenies_403(t *testing.T) {
	q := &fakeFAQueries{
		faClient:   db.GetForwardAuthClientByHostRow{ClientID: "svc"},
		authorized: false,
		acct:       db.Account{ID: 42, Username: "alice"},
		pat:        db.PersonalAccessToken{ID: 7, AccountID: 42, Access: "selected_apps"},
		patGrants:  map[string]bool{"7/svc": true},
	}
	p, _ := newFAProvider(q)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_x", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("want 403, got %d", rec.Code)
	}
}

func TestForwardAuthVerify_PAT_PrecedesCookie(t *testing.T) {
	// A bad PAT plus a (would-be valid) cookie must still 401 — PAT header is terminal.
	q := &fakeFAQueries{
		faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"},
		patErr:   pgx.ErrNoRows,
	}
	p, store := newFAProvider(q)
	token, _ := mintFASession(context.Background(), store, liveFASession(42, "svc"), time.Hour)
	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_bad", faCookie(true, token)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401 (PAT header terminal), got %d", rec.Code)
	}
}

func TestForwardAuthVerify_ApplicationAuthorizationDoesNotSelectPAT(t *testing.T) {
	for _, authorization := range []string{"Bearer upstream-token", "Basic dXNlcjpwYXNz", "Bearer prohibitorum_pat_old"} {
		for _, withCookie := range []bool{true, false} {
			q := &fakeFAQueries{faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"}, authorized: true, acct: db.Account{ID: 42, Username: "alice"}}
			p, store := newFAProvider(q)
			var cookie *http.Cookie
			want := http.StatusFound
			if withCookie {
				token, err := mintFASession(context.Background(), store, liveFASession(42, "svc"), time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				cookie, want = faCookie(true, token), http.StatusOK
			}
			req := faRequest("https", "app.acme.io", "/api", cookie)
			req.Header.Set("Authorization", authorization)
			rec := httptest.NewRecorder()
			p.HandleForwardAuthVerify(rec, req)
			if rec.Code != want || q.patLookups != 0 || req.Header.Get("Authorization") != authorization {
				t.Fatalf("authorization=%q cookie=%v: status=%d lookups=%d header=%q", authorization, withCookie, rec.Code, q.patLookups, req.Header.Get("Authorization"))
			}
		}
	}
}

func TestForwardAuthVerify_MalformedPATHeaderNeverFallsBack(t *testing.T) {
	for _, values := range [][]string{{""}, {" "}, {"Bearer token"}, {"one,two"}, {"one", "two"}, {" prohibitorum_pat_x"}, {"prohibitorum_pat_x "}} {
		q := &fakeFAQueries{faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"}, authorized: true, acct: db.Account{ID: 42}}
		p, store := newFAProvider(q)
		token, err := mintFASession(context.Background(), store, liveFASession(42, "svc"), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		req := faRequest("https", "app.acme.io", "/api", faCookie(true, token))
		req.Header[http.CanonicalHeaderKey("X-Prohibitorum-PAT")] = values
		rec := httptest.NewRecorder()
		p.HandleForwardAuthVerify(rec, req)
		if rec.Code != http.StatusUnauthorized || q.patLookups != 0 || rec.Header().Get("Location") != "" {
			t.Fatalf("values=%q: status=%d lookups=%d location=%q", values, rec.Code, q.patLookups, rec.Header().Get("Location"))
		}
	}
}

// ---------------------------------------------------------------------------
// Audit-emission tests: denied PAT, denied cookie session, unknown PAT
// ---------------------------------------------------------------------------

// newFAProviderAudit is like newFAProvider but also returns the recording audit
// writer so tests can inspect emitted records.
func newFAProviderAudit(q db.Querier) (*Provider, kv.Store, *recordingAudit) {
	p, store := newFAProvider(q)
	ra := &recordingAudit{}
	p.audit = ra
	return p, store, ra
}

// TestForwardAuthAudit_PAT_RBACDenied asserts that a PAT that resolves to a
// known account but is denied by RBAC emits an oidc_client|access_denied record
// with principal_kind=pat and the correct client_id and AccountID.
func TestForwardAuthAudit_PAT_RBACDenied(t *testing.T) {
	const acctID int32 = 42
	q := &fakeFAQueries{
		faClient:   db.GetForwardAuthClientByHostRow{ClientID: "svc"},
		authorized: false,
		acct:       db.Account{ID: acctID, Username: "alice"},
		pat:        db.PersonalAccessToken{ID: 7, AccountID: acctID, Access: "all_apps"},
	}
	p, _, ra := newFAProviderAudit(q)

	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_x", nil))

	if rec.Code != http.StatusForbidden {
		t.Fatalf("want 403, got %d", rec.Code)
	}

	var found *audit.Record
	for i := range ra.records {
		r := &ra.records[i]
		if r.Factor == audit.FactorOIDCClient && r.Event == audit.EventAccessDenied {
			found = r
			break
		}
	}
	if found == nil {
		t.Fatal("expected oidc_client|access_denied audit record, got none")
	}
	if found.AccountID == nil || *found.AccountID != acctID {
		t.Errorf("AccountID = %v, want %d", found.AccountID, acctID)
	}
	if got := found.Detail["principal_kind"]; got != "pat" {
		t.Errorf("principal_kind = %v, want pat", got)
	}
	if got := found.Detail["client_id"]; got != "svc" {
		t.Errorf("client_id = %v, want svc", got)
	}
	if got := found.Detail["reason"]; got != "no_matching_group" {
		t.Errorf("reason = %v, want no_matching_group", got)
	}
}

// TestForwardAuthAudit_Cookie_RBACDenied asserts that a valid forward-auth
// session cookie that is denied by RBAC emits an oidc_client|access_denied
// record with principal_kind=session.
func TestForwardAuthAudit_Cookie_RBACDenied(t *testing.T) {
	ctx := context.Background()
	const acctID int32 = 42
	q := &fakeFAQueries{
		faClient:   db.GetForwardAuthClientByHostRow{ClientID: "svc", Disabled: false},
		authorized: false, // RBAC denies
		acct:       db.Account{ID: acctID, Username: "alice"},
	}
	p, store, ra := newFAProviderAudit(q)

	token, err := mintFASession(ctx, store, liveFASession(acctID, "svc"), time.Hour)
	if err != nil {
		t.Fatalf("mintFASession: %v", err)
	}
	cookie := faCookie(true, token)

	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faRequest("https", "app.acme.io", "/dashboard", cookie))

	// Falls through to 302 redirect after denial.
	if rec.Code != http.StatusFound {
		t.Fatalf("want 302, got %d", rec.Code)
	}

	var found *audit.Record
	for i := range ra.records {
		r := &ra.records[i]
		if r.Factor == audit.FactorOIDCClient && r.Event == audit.EventAccessDenied {
			found = r
			break
		}
	}
	if found == nil {
		t.Fatal("expected oidc_client|access_denied audit record, got none")
	}
	if found.AccountID == nil || *found.AccountID != acctID {
		t.Errorf("AccountID = %v, want %d", found.AccountID, acctID)
	}
	if got := found.Detail["principal_kind"]; got != "session" {
		t.Errorf("principal_kind = %v, want session", got)
	}
	if got := found.Detail["client_id"]; got != "svc" {
		t.Errorf("client_id = %v, want svc", got)
	}
}

// TestForwardAuthAudit_PAT_Unknown asserts that an unresolvable PAT emits a
// personal_access_token|fail record with reason=pat_unknown.
func TestForwardAuthAudit_PAT_Unknown(t *testing.T) {
	q := &fakeFAQueries{
		faClient: db.GetForwardAuthClientByHostRow{ClientID: "svc"},
		patErr:   pgx.ErrNoRows,
	}
	p, _, ra := newFAProviderAudit(q)

	rec := httptest.NewRecorder()
	p.HandleForwardAuthVerify(rec, faPATRequest("app.acme.io", "prohibitorum_pat_bad", nil))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", rec.Code)
	}

	var found *audit.Record
	for i := range ra.records {
		r := &ra.records[i]
		if r.Factor == audit.FactorPAT && r.Event == audit.EventFail {
			found = r
			break
		}
	}
	if found == nil {
		t.Fatal("expected personal_access_token|fail audit record, got none")
	}
	if got := found.Detail["reason"]; got != "pat_unknown" {
		t.Errorf("reason = %v, want pat_unknown", got)
	}
	if found.AccountID != nil {
		t.Errorf("AccountID should be nil for unresolved PAT, got %v", *found.AccountID)
	}
}
