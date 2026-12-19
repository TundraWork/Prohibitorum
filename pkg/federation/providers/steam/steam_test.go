package steam

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestBuildAuthURL(t *testing.T) {
	got := BuildAuthURL("https://idp.example.com", "https://idp.example.com/cb?state=abc")
	if !strings.HasPrefix(got, "https://steamcommunity.com/openid/login?") {
		t.Fatalf("wrong endpoint: %s", got)
	}
	u, _ := url.Parse(got)
	q := u.Query()
	if q.Get("openid.mode") != "checkid_setup" || q.Get("openid.claimed_id") != identifierSelect ||
		q.Get("openid.return_to") != "https://idp.example.com/cb?state=abc" {
		t.Fatalf("bad params: %v", q)
	}
}

func steamMock(t *testing.T, valid bool) (*httptest.Server, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("openid.mode") != "check_authentication" {
			t.Errorf("mock got mode %q, want check_authentication", r.FormValue("openid.mode"))
		}
		if valid {
			_, _ = w.Write([]byte("ns:http://specs.openid.net/auth/2.0\nis_valid:true\n"))
		} else {
			_, _ = w.Write([]byte("ns:http://specs.openid.net/auth/2.0\nis_valid:false\n"))
		}
	}))
	restore := SetEndpoints(srv.URL, srv.URL)
	return srv, func() { srv.Close(); restore() }
}

// validParams is a complete id_res callback for returnTo, as Steam sends it:
// the return_to parameters plus every id_res field. Call it after steamMock so
// op_endpoint names the mock.
func validParams(returnTo, claimedID string) url.Values {
	p := url.Values{
		"openid.ns":             {nsOpenID2},
		"openid.mode":           {"id_res"},
		"openid.op_endpoint":    {loginEndpoint},
		"openid.return_to":      {returnTo},
		"openid.claimed_id":     {claimedID},
		"openid.identity":       {claimedID},
		"openid.response_nonce": {"2026-12-19T00:00:00Zabc"},
		"openid.assoc_handle":   {"1234567890"},
		"openid.sig":            {"whatever"},
		"openid.signed":         {"signed,op_endpoint,claimed_id,identity,return_to,response_nonce,assoc_handle"},
	}
	if u, err := url.Parse(returnTo); err == nil {
		for k, v := range u.Query() {
			p[k] = v
		}
	}
	return p
}

func TestVerify(t *testing.T) {
	const rt = "https://idp.example.com/cb?state=abc"
	const good = "https://steamcommunity.com/openid/id/76561198000000000"

	t.Run("valid", func(t *testing.T) {
		_, done := steamMock(t, true)
		defer done()
		id, err := Verify(context.Background(), http.DefaultClient, validParams(rt, good), rt)
		if err != nil || id != "76561198000000000" {
			t.Fatalf("id=%q err=%v", id, err)
		}
	})
	t.Run("is_valid false", func(t *testing.T) {
		_, done := steamMock(t, false)
		defer done()
		if _, err := Verify(context.Background(), http.DefaultClient, validParams(rt, good), rt); err == nil {
			t.Fatal("expected error on is_valid:false")
		}
	})
	t.Run("return_to mismatch", func(t *testing.T) {
		_, done := steamMock(t, true)
		defer done()
		if _, err := Verify(context.Background(), http.DefaultClient, validParams(rt, good), "https://evil.example/cb"); err == nil {
			t.Fatal("expected return_to mismatch error")
		}
	})
	t.Run("spoofed claimed_id host", func(t *testing.T) {
		_, done := steamMock(t, true)
		defer done()
		bad := "https://steamcommunity.com.evil.example/openid/id/76561198000000000"
		if _, err := Verify(context.Background(), http.DefaultClient, validParams(rt, bad), rt); err == nil {
			t.Fatal("expected claimed_id host rejection")
		}
	})
	t.Run("non-numeric claimed_id", func(t *testing.T) {
		_, done := steamMock(t, true)
		defer done()
		bad := "https://steamcommunity.com/openid/id/notanid"
		if _, err := Verify(context.Background(), http.DefaultClient, validParams(rt, bad), rt); err == nil {
			t.Fatal("expected claimed_id format rejection")
		}
	})
	t.Run("wrong mode", func(t *testing.T) {
		_, done := steamMock(t, true)
		defer done()
		p := validParams(rt, good)
		p.Set("openid.mode", "cancel")
		if _, err := Verify(context.Background(), http.DefaultClient, p, rt); err == nil {
			t.Fatal("expected wrong-mode rejection")
		}
	})
	t.Run("signed omits claimed_id", func(t *testing.T) {
		// is_valid:true but openid.signed does not cover claimed_id — the RP
		// must reject this per OpenID 2.0 §11.4.2 to prevent SteamID spoofing.
		_, done := steamMock(t, true)
		defer done()
		p := validParams(rt, good)
		p.Set("openid.signed", "op_endpoint,return_to,response_nonce,assoc_handle") // identity fields absent
		if _, err := Verify(context.Background(), http.DefaultClient, p, rt); err == nil {
			t.Fatal("expected error when openid.signed omits claimed_id/identity")
		}
	})
	t.Run("signed omits identity", func(t *testing.T) {
		// Covers the case where claimed_id is signed but identity is not.
		_, done := steamMock(t, true)
		defer done()
		p := validParams(rt, good)
		p.Set("openid.signed", "op_endpoint,claimed_id,return_to,response_nonce,assoc_handle") // identity absent
		if _, err := Verify(context.Background(), http.DefaultClient, p, rt); err == nil {
			t.Fatal("expected error when openid.signed omits identity")
		}
	})
}

// TestVerifyRejectsSplitAssertion covers PHB-239: Steam must check the same
// single value the RP then trusts, so a callback that could be read two ways
// is refused before Steam is asked, and Steam only ever sees the id_res fields.
func TestVerifyRejectsSplitAssertion(t *testing.T) {
	const rt = "https://idp.example.com/cb?state=abc"
	const attacker = "https://steamcommunity.com/openid/id/76561198000000001"
	const victim = "https://steamcommunity.com/openid/id/76561198000000002"

	var checks []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		checks = append(checks, r.PostForm)
		_, _ = w.Write([]byte("ns:http://specs.openid.net/auth/2.0\nis_valid:true\n"))
	}))
	defer srv.Close()
	defer SetEndpoints(srv.URL, srv.URL)()

	cases := map[string]func(url.Values){
		"repeated claimed_id": func(p url.Values) {
			p["openid.claimed_id"] = []string{victim, attacker}
			p["openid.identity"] = []string{victim, attacker}
		},
		"PHP-style alias": func(p url.Values) {
			p.Set("openid.claimed_id", victim)
			p.Set("openid.identity", victim)
			p.Set("openid_claimed_id", attacker)
		},
		"unknown openid field":   func(p url.Values) { p.Set("openid.ext1.value", "x") },
		"repeated state":         func(p url.Values) { p["state"] = []string{"abc", "abc"} },
		"foreign state":          func(p url.Values) { p.Set("state", "other") },
		"identity differs":       func(p url.Values) { p.Set("openid.identity", victim) },
		"foreign op_endpoint":    func(p url.Values) { p.Set("openid.op_endpoint", "https://evil.example/openid/login") },
		"wrong ns":               func(p url.Values) { p.Set("openid.ns", "http://openid.net/signon/1.1") },
		"missing response_nonce": func(p url.Values) { p.Del("openid.response_nonce") },
		"nonce not signed":       func(p url.Values) { p.Set("openid.signed", "op_endpoint,claimed_id,identity,return_to,assoc_handle") },
		"op_endpoint not signed": func(p url.Values) {
			p.Set("openid.signed", "claimed_id,identity,return_to,response_nonce,assoc_handle")
		},
		"return_to not signed": func(p url.Values) {
			p.Set("openid.signed", "op_endpoint,claimed_id,identity,response_nonce,assoc_handle")
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			checks = nil
			p := validParams(rt, attacker)
			mutate(p)
			if id, err := Verify(context.Background(), http.DefaultClient, p, rt); err == nil {
				t.Fatalf("accepted as %q", id)
			}
			if len(checks) != 0 {
				t.Fatalf("Steam was asked about a callback that should have been refused: %v", checks)
			}
		})
	}

	t.Run("Steam sees only the checked fields", func(t *testing.T) {
		checks = nil
		id, err := Verify(context.Background(), http.DefaultClient, validParams(rt, attacker), rt)
		if err != nil || id != "76561198000000001" {
			t.Fatalf("id=%q err=%v", id, err)
		}
		if len(checks) != 1 {
			t.Fatalf("check_authentication calls = %d", len(checks))
		}
		got := checks[0]
		if len(got) != len(idResFields) {
			t.Fatalf("check_authentication fields = %v", got)
		}
		for _, field := range idResFields {
			if len(got[field]) != 1 {
				t.Fatalf("%s sent %d times", field, len(got[field]))
			}
		}
		if got.Get("openid.mode") != "check_authentication" || got.Get("openid.claimed_id") != attacker {
			t.Fatalf("check_authentication body = %v", got)
		}
	})
}
