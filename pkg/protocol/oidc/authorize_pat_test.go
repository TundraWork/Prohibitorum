package oidc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/credential/pat"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
)

const (
	patOwnerID  int32 = 7
	patID       int32 = 91
	patRaw            = pat.Prefix + "abcdef"
	patRedirect       = "https://rp.example.com/callback"
)

// fakePATQueries answers the lookups PAT mode makes on top of the browser
// flow's, and counts the calls PAT mode must never make.
type fakePATQueries struct {
	*fakeAuthzQueries
	token       db.PersonalAccessToken
	tokenErr    error
	account     db.Account
	accountErr  error
	grants      bool
	grantsErr   error
	touched     []int32
	sessionRead int
}

func (f *fakePATQueries) GetPATByTokenHash(context.Context, []byte) (db.PersonalAccessToken, error) {
	return f.token, f.tokenErr
}

func (f *fakePATQueries) GetAccountByID(_ context.Context, id int32) (db.Account, error) {
	if f.accountErr == nil && id != f.account.ID {
		return db.Account{ID: id, Username: "other"}, nil // any other account exists
	}
	return f.account, f.accountErr
}

func (f *fakePATQueries) PATGrantsApp(context.Context, db.PATGrantsAppParams) (bool, error) {
	return f.grants, f.grantsErr
}

func (f *fakePATQueries) TouchPATLastUsed(_ context.Context, id int32) error {
	f.touched = append(f.touched, id)
	return nil
}

func (f *fakePATQueries) GetSession(ctx context.Context, id string) (db.Session, error) {
	f.sessionRead++
	return f.fakeAuthzQueries.GetSession(ctx, id)
}

func (f *fakePATQueries) GetAccountEmailByAddress(context.Context, db.GetAccountEmailByAddressParams) (db.GetAccountEmailByAddressRow, error) {
	return db.GetAccountEmailByAddressRow{}, pgx.ErrNoRows
}

type patHarness struct {
	p       *Provider
	q       *fakePATQueries
	audit   *recordingAudit
	created time.Time
}

func newPATHarness(t *testing.T) *patHarness {
	t.Helper()
	created := time.Now().Add(-time.Hour).Truncate(time.Second)
	inner := &fakeAuthzQueries{client: validClient()}
	q := &fakePATQueries{
		fakeAuthzQueries: inner,
		token: db.PersonalAccessToken{
			ID: patID, AccountID: patOwnerID, Access: string(pat.AccessAllApps),
			CreatedAt: pgtype.Timestamptz{Time: created, Valid: true},
		},
		account: db.Account{ID: patOwnerID, Username: "Owner"},
	}
	row, _ := testSigningKeyRow(t)
	rec := &recordingAudit{}
	p := &Provider{
		cfg:     &configx.Config{OIDC: configx.OIDCConfig{Issuer: testIssuer}},
		queries: q,
		kv:      kv.NewMemoryStore(),
		audit:   rec,
		rl:      authn.NewRateLimiter(),
		access:  authzFromAuthorizeQueries(inner),
		deks:    oidcTestDEKs,
		keys:    newKeyCache(&fakeSigningKeyQueries{rows: []db.SigningKey{row}}, oidcTestDEKs),
	}
	return &patHarness{p: p, q: q, audit: rec, created: created}
}

func (h *patHarness) do(v url.Values, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/oauth/authorize?"+v.Encode(), nil)
	if len(header) == 0 {
		header = []string{patRaw}
	}
	req.Header[http.CanonicalHeaderKey(pat.HeaderName)] = header
	rec := httptest.NewRecorder()
	h.p.HandleAuthorize(rec, req)
	return rec
}

// code asserts a 302 to the RP carrying a code and returns the stored state.
func (h *patHarness) code(t *testing.T, rec *httptest.ResponseRecorder) *authCode {
	t.Helper()
	if rec.Code != http.StatusFound {
		t.Fatalf("want 302, got %d (%s)", rec.Code, rec.Body.String())
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	code := loc.Query().Get("code")
	if !strings.HasPrefix(loc.String(), patRedirect) || code == "" {
		t.Fatalf("want a code at the RP, got Location=%q", loc)
	}
	ac, err := consumeCode(context.Background(), h.p.kv, code)
	if err != nil {
		t.Fatal(err)
	}
	return ac
}

func (h *patHarness) wantRPError(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusFound || !strings.HasPrefix(loc, patRedirect) {
		t.Fatalf("want a redirect to the RP, got %d Location=%q", rec.Code, loc)
	}
	u, _ := url.Parse(loc)
	if got := u.Query().Get("error"); got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
	if u.Query().Get("state") != "xyz-state" {
		t.Fatalf("state missing from %q", loc)
	}
	if u.Query().Get("code") != "" {
		t.Fatal("an error redirect carried a code")
	}
}

func (h *patHarness) wantDirect(t *testing.T, rec *httptest.ResponseRecorder, status int, errCode string) {
	t.Helper()
	if rec.Code != status || rec.Header().Get("Location") != "" {
		t.Fatalf("want direct %d, got %d Location=%q", status, rec.Code, rec.Header().Get("Location"))
	}
	if !strings.Contains(rec.Body.String(), `"`+errCode+`"`) {
		t.Fatalf("body %q lacks %q", rec.Body.String(), errCode)
	}
}

func TestAuthorizePAT_IssuesCode(t *testing.T) {
	h := newPATHarness(t)
	rec := h.do(baseParams())
	ac := h.code(t, rec)
	if ac.AccountID != patOwnerID || ac.PATID != patID || ac.SessionID != "" {
		t.Fatalf("code = %+v", ac)
	}
	if !ac.AuthTime.Equal(h.created) {
		t.Fatalf("AuthTime = %v, want %v", ac.AuthTime, h.created)
	}
	if len(ac.AMR) != 1 || ac.AMR[0] != "pat" || ac.ACR != "" {
		t.Fatalf("amr/acr = %v / %q", ac.AMR, ac.ACR)
	}
	if rec.Header().Get("Set-Cookie") != "" {
		t.Fatal("PAT mode set a cookie")
	}
	if len(h.q.touched) != 1 || h.q.touched[0] != patID {
		t.Fatalf("touched = %v", h.q.touched)
	}
	var found bool
	for _, r := range h.audit.records {
		if r.Event == audit.EventUse && r.Detail["pat_id"] == patID {
			found = true
		}
	}
	if !found {
		t.Fatalf("no use record with pat_id: %+v", h.audit.records)
	}
}

func TestAuthorizePAT_IgnoresCookieSession(t *testing.T) {
	h := newPATHarness(t)
	req := authedReq(baseParams()) // browser session for account 42
	req.Header.Set(pat.HeaderName, patRaw)
	rec := httptest.NewRecorder()
	h.p.HandleAuthorize(rec, req)
	ac := h.code(t, rec)
	if ac.AccountID != patOwnerID || ac.SessionID != "" {
		t.Fatalf("code = %+v", ac)
	}
	if h.q.sessionRead != 0 {
		t.Fatal("PAT mode read a session")
	}
}

func TestAuthorizePAT_InvalidHeader(t *testing.T) {
	cases := map[string][]string{
		"empty":     {""},
		"two":       {patRaw, patRaw},
		"no prefix": {"abcdef"},
		"space":     {patRaw + " x"},
		"comma":     {patRaw + ",x"},
	}
	for name, header := range cases {
		t.Run(name, func(t *testing.T) {
			h := newPATHarness(t)
			rec := h.do(baseParams(), header...)
			h.wantDirect(t, rec, http.StatusUnauthorized, "invalid_token")
			if !strings.Contains(rec.Header().Get("WWW-Authenticate"), "invalid_token") {
				t.Fatalf("WWW-Authenticate = %q", rec.Header().Get("WWW-Authenticate"))
			}
		})
	}
}

func TestAuthorizePAT_TokenNotLive(t *testing.T) {
	cases := map[string]struct {
		mutate func(*fakePATQueries)
		status int
		code   string
		reason string
	}{
		"unknown token":  {func(q *fakePATQueries) { q.tokenErr = pgx.ErrNoRows }, 401, "invalid_token", "pat_unknown"},
		"owner disabled": {func(q *fakePATQueries) { q.account.Disabled = true }, 401, "invalid_token", "account_disabled"},
		"owner missing":  {func(q *fakePATQueries) { q.accountErr = pgx.ErrNoRows }, 401, "invalid_token", "account_missing"},
		"token lookup":   {func(q *fakePATQueries) { q.tokenErr = context.DeadlineExceeded }, 503, "temporarily_unavailable", ""},
		"owner lookup":   {func(q *fakePATQueries) { q.accountErr = context.DeadlineExceeded }, 503, "temporarily_unavailable", ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := newPATHarness(t)
			c.mutate(h.q)
			h.wantDirect(t, h.do(baseParams()), c.status, c.code)
			if c.reason != "" {
				var found bool
				for _, r := range h.audit.records {
					if r.Factor == audit.FactorPAT && r.Event == audit.EventFail && r.Detail["reason"] == c.reason {
						found = true
					}
				}
				if !found {
					t.Fatalf("no %s record: %+v", c.reason, h.audit.records)
				}
			}
			if len(h.q.touched) != 0 {
				t.Fatal("a failed request touched the token")
			}
		})
	}
}

func TestAuthorizePAT_AppNotGranted(t *testing.T) {
	t.Run("selected app not listed", func(t *testing.T) {
		h := newPATHarness(t)
		h.q.token.Access = string(pat.AccessSelectedApps)
		h.wantDirect(t, h.do(baseParams()), http.StatusForbidden, "access_denied")
		var found bool
		for _, r := range h.audit.records {
			if r.Factor == audit.FactorPAT && r.Detail["reason"] == "pat_app_not_granted" {
				found = true
			}
		}
		if !found {
			t.Fatalf("no pat_app_not_granted record: %+v", h.audit.records)
		}
	})
	t.Run("selected app listed", func(t *testing.T) {
		h := newPATHarness(t)
		h.q.token.Access = string(pat.AccessSelectedApps)
		h.q.grants = true
		h.code(t, h.do(baseParams()))
	})
	t.Run("grant lookup fails closed", func(t *testing.T) {
		h := newPATHarness(t)
		h.q.token.Access = string(pat.AccessSelectedApps)
		h.q.grantsErr = context.DeadlineExceeded
		h.wantDirect(t, h.do(baseParams()), http.StatusServiceUnavailable, "temporarily_unavailable")
		for _, r := range h.audit.records {
			if r.Detail["reason"] == "pat_app_not_granted" {
				t.Fatalf("a failed lookup was audited as a refused grant: %+v", r)
			}
		}
	})
	t.Run("policy denies all_apps", func(t *testing.T) {
		h := newPATHarness(t)
		h.q.denied = true
		h.wantDirect(t, h.do(baseParams()), http.StatusForbidden, "access_denied")
	})
	t.Run("policy denies an admin owner", func(t *testing.T) {
		h := newPATHarness(t)
		h.q.denied = true
		h.q.account.Role = "admin"
		h.wantDirect(t, h.do(baseParams()), http.StatusForbidden, "access_denied")
	})
}

func TestAuthorizePAT_RefusesForwardAuthClient(t *testing.T) {
	h := newPATHarness(t)
	h.q.client.ForwardAuthEnabled = true
	rec := h.do(baseParams())
	h.wantDirect(t, rec, http.StatusForbidden, "access_denied")
	var found bool
	for _, r := range h.audit.records {
		if r.Factor == audit.FactorPAT && r.Detail["reason"] == "pat_forward_auth_client" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no pat_forward_auth_client record: %+v", h.audit.records)
	}
	// The same token still signs in to an ordinary OIDC client.
	h.q.client.ForwardAuthEnabled = false
	h.code(t, h.do(baseParams()))
}

func TestAuthorizePAT_NeverRedirectsToProhibitorumPages(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(h *patHarness, v url.Values)
		wantEr string // "" means a code is issued
	}{
		{"prompt login", func(_ *patHarness, v url.Values) { v.Set("prompt", "login") }, "login_required"},
		{"prompt select_account", func(_ *patHarness, v url.Values) { v.Set("prompt", "select_account") }, "account_selection_required"},
		{"prompt consent", func(_ *patHarness, v url.Values) { v.Set("prompt", "consent") }, "consent_required"},
		{"prompt none still issues", func(_ *patHarness, v url.Values) { v.Set("prompt", "none") }, ""},
		{"max_age exceeded", func(_ *patHarness, v url.Values) { v.Set("max_age", "60") }, "login_required"},
		{"max_age satisfied", func(_ *patHarness, v url.Values) { v.Set("max_age", "7200") }, ""},
		{"reauth nonce is not honoured", func(h *patHarness, v url.Values) {
			nonce, err := authn.DemandReauth(context.Background(), h.p.kv, "oidc:reauth:", patOwnerID)
			if err != nil {
				panic(err)
			}
			v.Set("max_age", "60")
			v.Set("reauth", nonce)
		}, "login_required"},
		{"login_hint other", func(_ *patHarness, v url.Values) { v.Set("login_hint", "someone-else") }, "login_required"},
		{"login_hint owner", func(_ *patHarness, v url.Values) { v.Set("login_hint", "OWNER") }, ""},
		{"id_token_hint other", func(h *patHarness, v url.Values) { v.Set("id_token_hint", h.hint(t, patOwnerID+1)) }, "login_required"},
		{"id_token_hint owner", func(h *patHarness, v url.Values) { v.Set("id_token_hint", h.hint(t, patOwnerID)) }, ""},
		{"id_token_hint garbage", func(_ *patHarness, v url.Values) { v.Set("id_token_hint", "nope") }, ""},
		{"consent required, none stored", func(h *patHarness, _ url.Values) { h.q.client.RequireConsent = true }, "consent_required"},
		{"consent stored", func(h *patHarness, _ url.Values) {
			h.q.client.RequireConsent = true
			h.q.granted = []string{"openid", "profile"}
		}, ""},
		{"maintenance", func(h *patHarness, _ url.Values) {
			h.p.maintenance = func(context.Context) bool { return true }
		}, "temporarily_unavailable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newPATHarness(t)
			v := baseParams()
			c.setup(h, v)
			rec := h.do(v)
			if c.wantEr == "" {
				h.code(t, rec)
				return
			}
			h.wantRPError(t, rec, c.wantEr)
			if len(h.q.touched) != 0 {
				t.Fatal("a refused request touched the token")
			}
		})
	}
}

func (h *patHarness) hint(t *testing.T, accountID int32) string {
	t.Helper()
	token, err := h.p.signJWT(context.Background(), map[string]any{
		"iss": testIssuer, "sub": "subject", "aud": "rp-1",
		internalAccountIDClaim: accountID,
		"exp":                  time.Now().Add(-time.Hour).Unix(),
	}, "JWT")
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestAuthorizePAT_ClientErrorsUnchanged(t *testing.T) {
	t.Run("unknown client goes to the error page", func(t *testing.T) {
		h := newPATHarness(t)
		h.q.clientErr = pgx.ErrNoRows
		rec := h.do(baseParams())
		loc := rec.Header().Get("Location")
		if rec.Code != http.StatusFound || !strings.HasPrefix(loc, "/error?") {
			t.Fatalf("got %d Location=%q", rec.Code, loc)
		}
	})
	t.Run("bad redirect_uri goes to the error page", func(t *testing.T) {
		h := newPATHarness(t)
		v := baseParams()
		v.Set("redirect_uri", "https://evil.example/cb")
		rec := h.do(v)
		if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/error?") {
			t.Fatalf("Location=%q", loc)
		}
	})
	t.Run("invalid token wins over unknown client", func(t *testing.T) {
		h := newPATHarness(t)
		h.q.clientErr = pgx.ErrNoRows
		h.q.tokenErr = pgx.ErrNoRows
		h.wantDirect(t, h.do(baseParams()), http.StatusUnauthorized, "invalid_token")
	})
}
