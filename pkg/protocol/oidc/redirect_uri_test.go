package oidc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRedirectURIRegistered(t *testing.T) {
	registered := []string{
		"https://rp.example.com/cb",
		"http://127.0.0.1/cli/cb",
		"http://[::1]:8000/cb?x=1",
		"http://localhost:8080/cb",
	}
	for _, tc := range []struct {
		uri  string
		want bool
	}{
		{"https://rp.example.com/cb", true},
		{"https://rp.example.com:8443/cb", false},
		{"http://127.0.0.1/cli/cb", true},
		{"http://127.0.0.1:51004/cli/cb", true},
		{"http://127.0.0.1:51004/cli/other", false},
		{"http://127.0.0.1:51004/cli/cb?extra=1", false},
		{"http://127.0.0.1:51004/cli/cb#f", false},
		{"http://u@127.0.0.1:51004/cli/cb", false},
		{"http://127.0.0.2:51004/cli/cb", false},
		{"https://127.0.0.1:51004/cli/cb", false},
		{"http://[::1]:9/cb?x=1", true},
		{"http://[::1]:9/cb", false},
		// A loopback host name keeps its exact match only.
		{"http://localhost:8080/cb", true},
		{"http://localhost:9090/cb", false},
		{"", false},
	} {
		if got := redirectURIRegistered(registered, tc.uri); got != tc.want {
			t.Errorf("redirectURIRegistered(%q) = %v, want %v", tc.uri, got, tc.want)
		}
	}
}

func TestValidateRedirectURIs(t *testing.T) {
	for _, ok := range []string{
		"https://rp.example.com/cb",
		"https://rp.example.com:8443/cb?tenant=a",
		"http://127.0.0.1/cb",
		"http://localhost:8080/rp/cb",
		"com.example.app:/oauth2redirect",
		"myapp://callback",
	} {
		if err := ValidateRedirectURIs([]string{ok}); err != nil {
			t.Errorf("ValidateRedirectURIs(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{
		"rp",
		"/cb",
		"//rp.example.com/cb",
		"https://rp.example.com/cb#frag",
		"https://rp.example.com/cb#",
		"https://user:pw@rp.example.com/cb",
		"https://*.example.com/cb",
		"javascript:alert(1)",
		"JavaScript:alert(1)",
		"data:text/html,x",
		"https:rp.example.com",
		"https:///cb",
	} {
		err := ValidateRedirectURIs([]string{"https://ok.example.com/cb", bad})
		if !errors.Is(err, ErrInvalidRedirectURI) {
			t.Errorf("ValidateRedirectURIs(%q) = %v, want ErrInvalidRedirectURI", bad, err)
		}
	}
}

// A native app registers its loopback callback once and listens on whatever
// port it gets (RFC 8252 §7.3); the code goes back to that port.
func TestAuthorize_LoopbackAnyPort(t *testing.T) {
	client := validClient()
	client.RedirectUris = []string{"http://127.0.0.1/cb"}
	q := &fakeAuthzQueries{client: client, session: validSession()}
	p := newProvider(q, &recordingAudit{})

	v := baseParams()
	v.Set("redirect_uri", "http://127.0.0.1:53111/cb")
	rec := httptest.NewRecorder()
	p.HandleAuthorize(rec, authedReq(v))

	if loc := rec.Result().Header.Get("Location"); !strings.HasPrefix(loc, "http://127.0.0.1:53111/cb?") || redirectQuery(t, rec).Get("code") == "" {
		t.Fatalf("want a code at the request's port, got Location=%q", loc)
	}
	ac, err := consumeCode(context.Background(), p.kv, redirectQuery(t, rec).Get("code"))
	if err != nil || ac.RedirectURI != "http://127.0.0.1:53111/cb" {
		t.Fatalf("code redirect_uri = %+v (%v), want the request's own URI for the token endpoint", ac, err)
	}
}

func TestAuthorize_DuplicateParam_DirectError(t *testing.T) {
	for _, param := range []string{"redirect_uri", "scope", "state"} {
		q := &fakeAuthzQueries{client: validClient(), session: validSession()}
		p := newProvider(q, &recordingAudit{})
		v := baseParams()
		v.Add(param, v.Get(param))

		rec := httptest.NewRecorder()
		p.HandleAuthorize(rec, authedReq(v))
		if loc := rec.Result().Header.Get("Location"); rec.Code != http.StatusFound || !strings.HasPrefix(loc, "/error?error=invalid_request&ref=") {
			t.Fatalf("%s twice: %d Location=%q, want the error page", param, rec.Code, loc)
		}
	}
}

func TestAuthorize_RequestObjectRefused(t *testing.T) {
	for param, want := range map[string]string{
		"request":     errCodeRequestNotSupported,
		"request_uri": errCodeRequestURINotSupported,
	} {
		q := &fakeAuthzQueries{client: validClient(), session: validSession()}
		p := newProvider(q, &recordingAudit{})
		v := baseParams()
		v.Set(param, "eyJhbGciOiJub25lIn0.e30.")

		rec := httptest.NewRecorder()
		p.HandleAuthorize(rec, authedReq(v))
		got := redirectQuery(t, rec)
		if got.Get("error") != want || got.Get("code") != "" || got.Get("state") != "xyz-state" {
			t.Fatalf("%s: redirect query %v, want error=%s and no code", param, got, want)
		}
	}
}
