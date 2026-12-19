package server

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/db"
	"prohibitorum/pkg/federation"
	sessstore "prohibitorum/pkg/session"
)

// TestInviteIdentityClaimableOnlyByVerifyingBrowser covers PHB-207: the
// bearer of an invitation link who gets someone else's browser to verify an
// upstream identity for it cannot claim that identity from their own browser.
// The snapshot records the verifying browser; completion from any other
// browser treats the invitation as unverified, while the verifying browser
// still finishes with the identity linked.
func TestInviteIdentityClaimableOnlyByVerifyingBrowser(t *testing.T) {
	for _, bound := range []bool{true, false} {
		name := "unbound invitation"
		if bound {
			name = "invitation bound to the provider"
		}
		t.Run(name, func(t *testing.T) {
			h := newInviteTestServer(t)
			slug := seedProviderWithMode(t, h, "mockop-csrf", federation.ModeInviteOnly)
			const token = "attacker-invite"
			enr := validInvite(token, slug)
			if !bound {
				enr.ExpectedUpstreamIdpSlug = pgtype.Text{}
			}
			enr.RequireLocalCredential = true
			h.q.seedEnrollment(enr)
			h.op.SetClaims("victim-upstream-sub", "victim@example.com", true, "victim", "Victim Person")

			// The victim's browser verifies its upstream identity.
			victimJar, _ := cookiejar.New(nil)
			h.client.Jar = victimJar
			loc, resp := h.driveStartFederation(t, token, "", slug)
			if resp.StatusCode != http.StatusFound || loc == "" {
				t.Fatalf("start-federation: status %d loc %q", resp.StatusCode, loc)
			}
			code, state, iss := driveAuthorize(t, loc)
			cb := h.hitCallback(t, slug, url.Values{"code": {code}, "state": {state}, "iss": {iss}})
			if got := cb.Header.Get("Location"); got != "/enroll/"+token {
				t.Fatalf("callback Location = %q", got)
			}
			snap, err := h.q.GetEnrollmentByToken(t.Context(), token)
			if err != nil {
				t.Fatal(err)
			}
			if snap.FederatedUpstreamSub.String != "victim-upstream-sub" || !snap.FederatedBrowserDigest.Valid {
				t.Fatalf("snapshot = %+v", snap)
			}
			var victimToken string
			for _, c := range victimJar.Cookies(&url.URL{Scheme: "http", Host: mustHost(t, h.srvTS.URL), Path: "/"}) {
				if c.Name == sessstore.InviteIdentityCookieName {
					victimToken = c.Value
				}
			}
			if !federation.BrowserBindingOK(snap.FederatedBrowserDigest.String, victimToken) {
				t.Fatal("the verifying browser did not get the invite-identity cookie")
			}

			finish := func(t *testing.T, cookie string) (*httptest.ResponseRecorder, *vrchatEnrollmentQueries) {
				t.Helper()
				s, q := newAtomicVRChatEnrollmentServer(t, snap, nil)
				provider := h.q.idpBySlug[slug]
				q.mu.Lock()
				q.providers = map[int64]db.UpstreamIdp{provider.ID: provider}
				q.mu.Unlock()
				secret, totpCode := passwordTOTPCandidate(t, s)
				req := passwordTOTPVerifyRequest(token, "claimant", "claimant-chosen-pass!", secret, totpCode)
				req.Header.Del("Cookie")
				if cookie != "" {
					req.AddCookie(&http.Cookie{Name: sessstore.InviteIdentityCookieName, Value: cookie})
				}
				w := httptest.NewRecorder()
				s.handleEnrollmentPasswordTOTPVerifyHTTP(w, req)
				return w, q
			}

			// The attacker, holding only the link, finishes in a browser
			// without the cookie: the victim's identity is not linked.
			w, q := finish(t, "")
			q.mu.Lock()
			identities := len(q.identities)
			q.mu.Unlock()
			if identities != 0 {
				t.Fatalf("another browser claimed the verified identity (status %d)", w.Code)
			}
			if bound && w.Code != http.StatusBadRequest {
				t.Fatalf("bound invitation finished without its identity: status %d body %s", w.Code, w.Body.String())
			}

			// The verifying browser finishes with the identity linked.
			w, q = finish(t, victimToken)
			if w.Code != http.StatusOK {
				t.Fatalf("verifying browser: status %d body %s", w.Code, w.Body.String())
			}
			q.mu.Lock()
			defer q.mu.Unlock()
			if len(q.identities) != 1 || q.identities[0].UpstreamSub != "victim-upstream-sub" {
				t.Fatalf("identities = %+v", q.identities)
			}
		})
	}
}

func mustHost(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}
