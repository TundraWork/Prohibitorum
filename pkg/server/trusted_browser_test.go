package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/db"
	sessstore "prohibitorum/pkg/session"
)

// TestPasswordBegin_SignedInBrowserIsNotLockedOutByOthers: failures from
// browsers that never signed in to the account lock them out, but the
// browser the owner signed in on before still signs in with the right
// password (PHB-245).
func TestPasswordBegin_SignedInBrowserIsNotLockedOutByOthers(t *testing.T) {
	s, f, _ := newSudoTestServer(t)
	const accountID int32 = 42
	s.queries = db.New(usernameRowDBTX{accountID: accountID})
	if err := s.passwordStore.Set(context.Background(), accountID, "correct horse battery staple"); err != nil {
		t.Fatal(err)
	}
	handler := browserKeyMW(s.config)(http.HandlerFunc(s.handlePasswordBeginHTTP))
	begin := func(password string, cookie *http.Cookie) int {
		req := httptest.NewRequest(http.MethodPost, "/auth/password/begin",
			strings.NewReader(`{"username":"alice","password":"`+password+`"}`))
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}

	for range 3 {
		if code := begin("guess", nil); code != http.StatusUnauthorized {
			t.Fatalf("wrong password: %d", code)
		}
	}
	if code := begin("correct horse battery staple", nil); code != http.StatusUnauthorized {
		t.Fatalf("a browser that never signed in escaped the lock: %d", code)
	}
	stranger := &http.Cookie{Name: sessstore.CookieNameFor(s.config, sessstore.BrowserCookieName), Value: strings.Repeat("s", 43)}
	if code := begin("correct horse battery staple", stranger); code != http.StatusUnauthorized {
		t.Fatalf("an unknown browser cookie escaped the lock: %d", code)
	}

	owner := &http.Cookie{Name: sessstore.CookieNameFor(s.config, sessstore.BrowserCookieName), Value: strings.Repeat("o", 43)}
	f.throttle.Trust(accountID, sessstore.BrowserKey(owner.Value))
	if code := begin("correct horse battery staple", owner); code != http.StatusOK {
		t.Fatalf("the owner's browser is locked out by others' failures: %d", code)
	}
}

// TestIssueBrowserSession_TrustsTheBrowser: signing in sets the long-lived
// browser cookie and records the browser for the account, keeping the value
// a browser already has.
func TestIssueBrowserSession_TrustsTheBrowser(t *testing.T) {
	s, f, _ := newTestServer(t)
	s.trustedBrowserOverride = f.throttle
	issue := func(req *http.Request) *http.Cookie {
		w := httptest.NewRecorder()
		if _, err := s.issueBrowserSession(w, req, sessstore.AttachParams{AccountID: 42, AMR: []string{"hwk"}}, ""); err != nil {
			t.Fatal(err)
		}
		for _, c := range w.Result().Cookies() {
			if c.Name == sessstore.CookieNameFor(s.config, sessstore.BrowserCookieName) {
				if !c.HttpOnly || c.MaxAge < int(authn.TrustedBrowserMaxAge.Seconds()) || c.Path != "/" {
					t.Fatalf("browser cookie = %+v", c)
				}
				return c
			}
		}
		t.Fatal("sign-in set no browser cookie")
		return nil
	}
	first := issue(httptest.NewRequest(http.MethodPost, "/", nil))
	trusted, _ := f.throttle.IsTrustedBrowser(context.Background(), db.IsTrustedBrowserParams{AccountID: 42, BrowserHash: sessstore.BrowserKey(first.Value)})
	if !trusted {
		t.Fatal("the browser was not recorded for the account")
	}
	again := httptest.NewRequest(http.MethodPost, "/", nil)
	again.AddCookie(first)
	if second := issue(again); second.Value != first.Value {
		t.Fatal("a second sign-in replaced the browser's value")
	}
}
