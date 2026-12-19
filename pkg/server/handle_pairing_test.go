package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/credential/pairing"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
	sessstore "prohibitorum/pkg/session"
)

// newPairingTestServer builds a Server wired for the pairing-complete
// handler: it reuses newTestServer (which provides kvStore, sessionStore,
// fake queries, audit, rateLimiter, clientIP) and adds the pairingStore +
// accountLookup override the handler needs.
func newPairingTestServer(t *testing.T) (*Server, *fakeAuthQueries) {
	t.Helper()
	s, f, _ := newTestServer(t)
	s.pairingStore = pairing.NewPairingStore(s.kvStore)
	// accountLookupQ() override so the handler can call GetAccountByID
	// without a live *db.Queries. fakeAuthQueries returns a synthetic
	// enabled account for any ID, which is what the pairing-complete
	// happy path needs.
	s.accountLookup = f
	s.sessionRowLookup = f
	return s, f
}

// pairCompleteRequest builds a POST /pair/complete request from the browser
// holding the pairing cookie with secret ("" sends no cookie).
func pairCompleteRequest(t *testing.T, s *Server, secret, returnTo string) *http.Request {
	t.Helper()
	path := "/api/prohibitorum/auth/devices/pair/complete"
	if returnTo != "" {
		path += "?return_to=" + url.QueryEscape(returnTo)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(`{}`)))
	if secret != "" {
		req.AddCookie(&http.Cookie{Name: sessstore.CookieNameFor(s.config, sessstore.PairingCookieName), Value: secret})
	}
	return req
}

// hwkApproval is a passkey-authenticated approval for accountID.
func hwkApproval(accountID int32) pairing.Approval {
	return pairing.Approval{AccountID: accountID, AMR: []string{"hwk"}}
}

// TestHandlePairComplete_ConcurrentExactlyOneSession proves the P1 race fix
// at the handler level: two concurrent /pair/complete calls on the SAME
// approved pairing produce exactly one 200 (session issued) and one
// pairing_not_found error. Before the fix, both could pass the status check
// and both issue sessions.
func TestHandlePairComplete_ConcurrentExactlyOneSession(t *testing.T) {
	s, f := newPairingTestServer(t)
	ctx := context.Background()
	const accountID = int32(42)
	f.accounts[accountID] = db.Account{ID: accountID, Username: "alice"}

	// Create + approve a pairing.
	p, secret, err := s.pairingStore.New(ctx, "ua/test", "127.0.0.1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	loaded, err := s.pairingStore.LookupByCode(ctx, p.Code)
	if err != nil {
		t.Fatalf("LookupByCode: %v", err)
	}
	if err := s.pairingStore.Approve(ctx, loaded, hwkApproval(accountID)); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	const n = 20
	var wg sync.WaitGroup
	start := make(chan struct{})
	var okCount, errCount int64

	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w := httptest.NewRecorder()
			s.handlePairCompleteHTTP(w, pairCompleteRequest(t, s, secret, ""))
			if w.Code == http.StatusOK {
				atomic.AddInt64(&okCount, 1)
			} else {
				atomic.AddInt64(&errCount, 1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if okCount != 1 {
		t.Fatalf("OK responses = %d, want exactly 1 (errs=%d)", okCount, errCount)
	}
	if errCount != n-1 {
		t.Fatalf("error responses = %d, want %d (oks=%d)", errCount, n-1, okCount)
	}

	// The canonical key now holds a consumed marker (not deleted) so a
	// second complete cannot resurrect the pairing. The code-index key
	// is gone (deleted by the winner).
	consumed, err := s.pairingStore.GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID after concurrent complete: %v (canonical key should hold consumed marker)", err)
	}
	if consumed.Status != pairing.PairingConsumed {
		t.Fatalf("canonical status after concurrent complete = %q, want %q", consumed.Status, pairing.PairingConsumed)
	}
	if _, err := s.kvStore.Get(ctx, "pairing:code:"+p.Code); err != kv.ErrKeyNotFound {
		t.Fatalf("code key after concurrent complete: err=%v, want ErrKeyNotFound", err)
	}
}

// TestHandlePairComplete_PendingFailsClosed ensures a pending (un-approved)
// pairing is rejected with pairing_not_approved (412) WITHOUT mutating the
// KV — the pairing stays pending and readable so the user can still approve
// it. A premature /complete must not destroy a valid pending ceremony.
func TestHandlePairComplete_PendingFailsClosed(t *testing.T) {
	s, _ := newPairingTestServer(t)
	ctx := context.Background()
	p, secret, err := s.pairingStore.New(ctx, "ua/test", "127.0.0.1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	w := httptest.NewRecorder()
	s.handlePairCompleteHTTP(w, pairCompleteRequest(t, s, secret, ""))
	if w.Code != http.StatusPreconditionRequired {
		t.Fatalf("pending complete: status = %d, want %d (pairing_not_approved)", w.Code, http.StatusPreconditionRequired)
	}
	// The pending pairing must still be present and still pending.
	stillPending, err := s.pairingStore.GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID after pending complete: %v (pairing must be preserved)", err)
	}
	if stillPending.Status != pairing.PairingPending {
		t.Fatalf("status after pending complete = %q, want %q (must not mutate)", stillPending.Status, pairing.PairingPending)
	}
}

// TestHandlePairComplete_MissingFailsClosed ensures a nonexistent pairingID
// returns pairing_not_found (404) without issuing a session.
func TestHandlePairComplete_MissingFailsClosed(t *testing.T) {
	s, _ := newPairingTestServer(t)
	w := httptest.NewRecorder()
	s.handlePairCompleteHTTP(w, pairCompleteRequest(t, s, "does-not-exist", ""))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing complete: status = %d, want %d (pairing_not_found)", w.Code, http.StatusNotFound)
	}
}

// TestHandlePairComplete_HappyPath verifies the single-winner flow issues a
// session with the correct account and returns a SessionView.
func TestHandlePairComplete_HappyPath(t *testing.T) {
	s, f := newPairingTestServer(t)
	ctx := context.Background()
	const accountID = int32(7)
	f.accounts[accountID] = db.Account{ID: accountID, Username: "bob"}

	p, secret, err := s.pairingStore.New(ctx, "ua/test", "127.0.0.1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	loaded, err := s.pairingStore.LookupByCode(ctx, p.Code)
	if err != nil {
		t.Fatalf("LookupByCode: %v", err)
	}
	if err := s.pairingStore.Approve(ctx, loaded, hwkApproval(accountID)); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	w := httptest.NewRecorder()
	s.handlePairCompleteHTTP(w, pairCompleteRequest(t, s, secret, ""))
	if w.Code != http.StatusOK {
		t.Fatalf("happy path: status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var resp pairCompleteResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Session.ID != accountID {
		t.Fatalf("session account ID = %d, want %d", resp.Session.ID, accountID)
	}
	if resp.Redirect != "/" {
		t.Fatalf("redirect = %q, want /", resp.Redirect)
	}
	// Pairing consumed — canonical key holds consumed marker.
	consumed, err := s.pairingStore.GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID after happy path: %v (canonical key should hold consumed marker)", err)
	}
	if consumed.Status != pairing.PairingConsumed {
		t.Fatalf("status after happy path = %q, want %q", consumed.Status, pairing.PairingConsumed)
	}
}

// TestHandlePairComplete_RememberCookieMaxAge pins the pairing page's
// remember choice: body remember=true → cookie Max-Age = rememberTTL;
// absent → no Max-Age (browser-session cookie).
func TestHandlePairComplete_RememberCookieMaxAge(t *testing.T) {
	for _, tc := range []struct {
		name       string
		remember   bool
		wantMaxAge int
	}{{"remembered", true, int((24 * time.Hour).Seconds())}, {"not remembered", false, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := newPairingTestServer(t)
			s.sessionStore = sessstore.NewSessionStore(s.kvStore, f, time.Hour, 24*time.Hour)
			ctx := context.Background()
			const accountID = int32(7)
			f.accounts[accountID] = db.Account{ID: accountID, Username: "bob"}
			p, secret, err := s.pairingStore.New(ctx, "ua/test", "127.0.0.1")
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := s.pairingStore.LookupByCode(ctx, p.Code)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.pairingStore.Approve(ctx, loaded, hwkApproval(accountID)); err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(map[string]any{"remember": tc.remember})
			req := httptest.NewRequest(http.MethodPost, "/api/prohibitorum/auth/devices/pair/complete", bytes.NewReader(body))
			req.AddCookie(&http.Cookie{Name: sessstore.CookieNameFor(s.config, sessstore.PairingCookieName), Value: secret})
			w := httptest.NewRecorder()
			s.handlePairCompleteHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
			}
			var sessCookie *http.Cookie
			for _, c := range w.Result().Cookies() {
				if isSessionCookie(c) {
					sessCookie = c
					break
				}
			}
			if sessCookie == nil {
				t.Fatal("no session cookie")
			}
			if sessCookie.MaxAge != tc.wantMaxAge {
				t.Errorf("MaxAge = %d, want %d", sessCookie.MaxAge, tc.wantMaxAge)
			}
		})
	}
}

func TestHandlePairComplete_ReturnTo(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"relative", "/oauth/authorize?client_id=x&response_type=code", "/oauth/authorize?client_id=x&response_type=code"},
		{"same-origin", "https://auth.example.test/oauth/authorize?client_id=x", "/oauth/authorize?client_id=x"},
		{"external", "https://evil.example/x", "/"},
		{"protocol-relative", "//evil.example/x", "/"},
		{"backslash", "/\\evil.example/x", "/"},
		{"javascript", "javascript:alert(1)", "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := newPairingTestServer(t)
			s.config.OIDC.Issuer = "https://auth.example.test"
			f.accounts[7] = db.Account{ID: 7, Username: "bob"}
			ctx := context.Background()
			p, secret, err := s.pairingStore.New(ctx, "ua/test", "127.0.0.1")
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := s.pairingStore.LookupByCode(ctx, p.Code)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.pairingStore.Approve(ctx, loaded, hwkApproval(7)); err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			s.handlePairCompleteHTTP(w, pairCompleteRequest(t, s, secret, tc.input))
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			var resp pairCompleteResp
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Redirect != tc.want {
				t.Fatalf("redirect=%q want=%q", resp.Redirect, tc.want)
			}
			if len(w.Result().Cookies()) == 0 {
				t.Fatal("missing new session cookie")
			}
		})
	}
}

// TestHandlePairStatus_ConsumedMapsToExpired proves the server-boundary
// mapping in handlePairStatusHTTP: a canonical consumed pairing record
// (the terminal marker left in KV after /pair/complete) is returned to the
// anonymous polling client as the existing terminal "expired" public
// state — never the internal "consumed" store state. The frontend Status
// union is pending|approved|expired; "consumed" is not a public state and
// would wedge the polling loop without a retry path.
func TestHandlePairStatus_ConsumedMapsToExpired(t *testing.T) {
	s, f := newPairingTestServer(t)
	ctx := context.Background()
	const accountID = int32(11)
	f.accounts[accountID] = db.Account{ID: accountID, Username: "carol"}

	// Create → approve → consume, leaving the consumed marker in KV.
	p, secret, err := s.pairingStore.New(ctx, "ua/test", "127.0.0.1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	loaded, err := s.pairingStore.LookupByCode(ctx, p.Code)
	if err != nil {
		t.Fatalf("LookupByCode: %v", err)
	}
	if err := s.pairingStore.Approve(ctx, loaded, hwkApproval(accountID)); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	w := httptest.NewRecorder()
	s.handlePairCompleteHTTP(w, pairCompleteRequest(t, s, secret, ""))
	if w.Code != http.StatusOK {
		t.Fatalf("complete: status = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	// The canonical record is now the consumed marker.
	consumed, err := s.pairingStore.GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID after consume: %v", err)
	}
	if consumed.Status != pairing.PairingConsumed {
		t.Fatalf("canonical status = %q, want %q (internal consumed marker)", consumed.Status, pairing.PairingConsumed)
	}

	// The anonymous status poll must surface "expired", not "consumed".
	req := httptest.NewRequest(http.MethodGet, "/api/prohibitorum/auth/devices/pair/status", nil)
	req.AddCookie(&http.Cookie{Name: sessstore.CookieNameFor(s.config, sessstore.PairingCookieName), Value: secret})
	sw := httptest.NewRecorder()
	s.handlePairStatusHTTP(sw, req)
	if sw.Code != http.StatusOK {
		t.Fatalf("status poll: HTTP %d, want 200; body=%s", sw.Code, sw.Body.String())
	}
	var resp pairStatusResp
	if err := json.Unmarshal(sw.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal status response: %v", err)
	}
	if resp.Status != "expired" {
		t.Fatalf("public status = %q, want %q (consumed must map to expired)", resp.Status, "expired")
	}
}

// beginPairing runs /pair/begin as a fresh browser and returns the response
// and the pairing cookie it set.
func beginPairing(t *testing.T, s *Server) (pairBeginResp, *http.Cookie) {
	t.Helper()
	w := httptest.NewRecorder()
	s.handlePairBeginHTTP(w, httptest.NewRequest(http.MethodPost, "/api/prohibitorum/auth/devices/pair/begin", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("begin: %d %s", w.Code, w.Body.String())
	}
	var begun pairBeginResp
	if err := json.Unmarshal(w.Body.Bytes(), &begun); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.Body.String(), "pairingId") {
		t.Fatalf("begin response names a pairing ID: %s", w.Body.String())
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == sessstore.CookieNameFor(s.config, sessstore.PairingCookieName) {
			return begun, c
		}
	}
	t.Fatal("begin set no pairing cookie")
	return begun, nil
}

// approveAs approves code through the real handler as a session that signed
// in just now with amr (and upstream IdP), so the recent-sign-in window is
// its fresh sudo.
func approveAs(t *testing.T, s *Server, f *fakeAuthQueries, accountID int32, amr []string, idp *int64, code string) {
	t.Helper()
	acct := db.Account{ID: accountID, Username: "approver"}
	f.accounts[accountID] = acct
	tok, data, err := s.sessionStore.Issue(context.Background(), accountID, "10.0.0.1", "ua/approver", amr, idp, false)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(pairApproveReq{Code: code})
	req := reqWithSession(http.MethodPost, "/api/prohibitorum/me/devices/pair/approve", string(body), "", &authn.Session{Account: &acct, Token: tok, Data: data})
	w := httptest.NewRecorder()
	s.handlePairApproveHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
}

// TestPairing_OnlyTheInitiatingBrowserRedeems: another member who sees the
// code learns nothing redeemable from lookup, and neither the code, the
// record ID nor a forged cookie redeems the approval; the browser that began
// the pairing still does (PHB-203).
func TestPairing_OnlyTheInitiatingBrowserRedeems(t *testing.T) {
	s, f := newPairingTestServer(t)
	begun, cookie := beginPairing(t, s)
	id := pairing.IDForSecret(cookie.Value)

	member := &authn.Session{Account: &db.Account{ID: 100, Username: "mallory"}, Token: "atk", Data: &authn.SessionData{}}
	lw := httptest.NewRecorder()
	s.handlePairLookupHTTP(lw, reqWithSession(http.MethodGet, "/api/prohibitorum/me/devices/pair/lookup?code="+url.QueryEscape(begun.Code), "", "", member))
	if lw.Code != http.StatusOK {
		t.Fatalf("lookup: %d %s", lw.Code, lw.Body.String())
	}
	if strings.Contains(lw.Body.String(), "pairingId") || strings.Contains(lw.Body.String(), id) {
		t.Fatalf("lookup leaks the pairing: %s", lw.Body.String())
	}

	approveAs(t, s, f, 1, []string{"hwk"}, nil, begun.Code)

	for name, req := range map[string]*http.Request{
		"no cookie":           pairCompleteRequest(t, s, "", ""),
		"record ID as cookie": pairCompleteRequest(t, s, id, ""),
		"code as cookie":      pairCompleteRequest(t, s, begun.Code, ""),
		"ID in body": httptest.NewRequest(http.MethodPost, "/api/prohibitorum/auth/devices/pair/complete",
			strings.NewReader(`{"pairingId":"`+id+`"}`)),
	} {
		w := httptest.NewRecorder()
		s.handlePairCompleteHTTP(w, req)
		if w.Code == http.StatusOK {
			t.Fatalf("%s: complete succeeded", name)
		}
		assertNoSessionCookieSet(t, w)
	}

	w := httptest.NewRecorder()
	s.handlePairCompleteHTTP(w, pairCompleteRequest(t, s, cookie.Value, ""))
	if w.Code != http.StatusOK {
		t.Fatalf("initiating browser: %d %s", w.Code, w.Body.String())
	}
	cleared := false
	for _, c := range w.Result().Cookies() {
		if c.Name == cookie.Name && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("complete did not clear the pairing cookie")
	}
}

// TestPairing_CookieAndRecordsHoldNothingRedeemable: in a secure deployment
// the pairing cookie is __Host-, HttpOnly and Strict; status reads it rather
// than a query parameter; and the audit rows carry only the short reference
// (PHB-240).
func TestPairing_CookieAndRecordsHoldNothingRedeemable(t *testing.T) {
	s, f := newPairingTestServer(t)
	s.config.PublicOrigins = []string{"https://auth.example.test"}
	begun, cookie := beginPairing(t, s)
	if cookie.Name != "__Host-"+sessstore.PairingCookieName || !cookie.HttpOnly || !cookie.Secure ||
		cookie.Path != "/" || cookie.Domain != "" || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge <= 0 {
		t.Fatalf("pairing cookie = %+v", cookie)
	}
	id := pairing.IDForSecret(cookie.Value)

	status := func(req *http.Request) string {
		w := httptest.NewRecorder()
		s.handlePairStatusHTTP(w, req)
		var resp pairStatusResp
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Status
	}
	if got := status(httptest.NewRequest(http.MethodGet, "/api/prohibitorum/auth/devices/pair/status?id="+id, nil)); got != "expired" {
		t.Fatalf("status by ?id= = %q, want expired", got)
	}
	withCookie := httptest.NewRequest(http.MethodGet, "/api/prohibitorum/auth/devices/pair/status", nil)
	withCookie.AddCookie(cookie)
	if got := status(withCookie); got != "pending" {
		t.Fatalf("status with cookie = %q, want pending", got)
	}

	approveAs(t, s, f, 1, []string{"hwk"}, nil, begun.Code)
	w := httptest.NewRecorder()
	s.handlePairCompleteHTTP(w, pairCompleteRequest(t, s, cookie.Value, ""))
	if w.Code != http.StatusOK {
		t.Fatalf("complete: %d %s", w.Code, w.Body.String())
	}
	refs := 0
	for _, ev := range f.events {
		detail := string(ev.Detail)
		if strings.Contains(detail, id) || strings.Contains(detail, cookie.Value) || strings.Contains(detail, "pairing_id") {
			t.Fatalf("audit detail holds a pairing value: %s", detail)
		}
		if strings.Contains(detail, `"pairing_ref":"`+id[:12]+`"`) {
			refs++
		}
	}
	if refs != 3 {
		t.Fatalf("audit rows with the pairing ref = %d, want 3 (begin, approve, complete)", refs)
	}
}

// TestPairing_SessionInheritsApproverAuthentication: the paired session
// claims the approver's amr and upstream IdP, never a hardware key that was
// not used (PHB-224).
func TestPairing_SessionInheritsApproverAuthentication(t *testing.T) {
	idp := int64(9)
	for _, tc := range []struct {
		name string
		amr  []string
		idp  *int64
	}{
		{"password and TOTP", []string{"pwd", "otp", "mfa"}, nil},
		{"federated", []string{"federated"}, &idp},
		{"passkey", []string{"hwk"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := newPairingTestServer(t)
			begun, cookie := beginPairing(t, s)
			approveAs(t, s, f, 77, tc.amr, tc.idp, begun.Code)
			w := httptest.NewRecorder()
			s.handlePairCompleteHTTP(w, pairCompleteRequest(t, s, cookie.Value, ""))
			if w.Code != http.StatusOK {
				t.Fatalf("complete: %d %s", w.Code, w.Body.String())
			}
			got := f.sessions[len(f.sessions)-1]
			if got.AccountID != 77 || !equalAmr(got.Amr, tc.amr) {
				t.Fatalf("paired session = %+v, want amr %v", got, tc.amr)
			}
			if (tc.idp == nil) != (got.UpstreamIdpID == nil) || (tc.idp != nil && *got.UpstreamIdpID != *tc.idp) {
				t.Fatalf("paired session upstream IdP = %v, want %v", got.UpstreamIdpID, tc.idp)
			}
		})
	}
}
