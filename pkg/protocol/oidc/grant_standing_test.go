package oidc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/appaccess"
	"prohibitorum/pkg/audit"
)

func refreshOnce(t *testing.T, h *tokenHarness, presented string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.p.HandleToken(rec, tokenReq(refreshForm(presented)))
	return rec
}

func auditedReason(records []audit.Record, reason string) bool {
	for _, r := range records {
		if r.Detail["reason"] == reason {
			return true
		}
	}
	return false
}

// PHB-210: removing an application from the connected applications withdraws
// consent; the application's refresh token stops minting tokens, and a scope
// the user no longer consents to is not served from the old grant.
func TestRefreshNeedsTheUsersConsent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		consent []string // nil: no consent row
		ok      bool
	}{
		{"consent covers the grant", []string{"openid", "profile", "offline_access"}, true},
		{"consent removed", nil, false},
		{"consent no longer covers a scope", []string{"openid", "offline_access"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTokenHarness(t)
			q := h.p.queries.(*fakeTokenQueries)
			client := q.clients[testClientID]
			client.RequireConsent = true
			q.clients[testClientID] = client
			if tc.consent != nil {
				q.consent = map[string][]string{"42/" + testClientID: tc.consent}
			}
			presented, _, err := issueRefresh(context.Background(), h.p.kv, grantFamily(), RefreshTokenTTL, RefreshTokenTTL)
			if err != nil {
				t.Fatal(err)
			}
			rec := refreshOnce(t, h, presented)
			if got := rec.Code == http.StatusOK; got != tc.ok {
				t.Fatalf("refresh %d %s, want ok=%v", rec.Code, rec.Body.String(), tc.ok)
			}
			if tc.ok {
				return
			}
			if !strings.Contains(rec.Body.String(), "invalid_grant") {
				t.Fatalf("refusal body %s", rec.Body.String())
			}
			if _, live := lookupRefresh(context.Background(), h.p.kv, presented); live {
				t.Fatal("a refused family is still stored")
			}
			if !auditedReason(h.audit.records, "consent_withdrawn") {
				t.Fatalf("no consent_withdrawn audit: %+v", h.audit.records)
			}
		})
	}
}

// PHB-231: a refresh family belongs to the instance of the client it was
// issued to; a client deleted and created again under the same client_id does
// not inherit it. A family recorded before the instance was is judged by age.
func TestRefreshFamilyStaysWithItsClientInstance(t *testing.T) {
	created := time.Date(2026, 11, 1, 0, 0, 0, 123456000, time.UTC)
	for _, tc := range []struct {
		name            string
		familyInstance  int64
		familyCreatedAt time.Time
		clientCreatedAt time.Time
		ok              bool
	}{
		{"same instance", created.UnixMicro(), created.Add(time.Hour), created, true},
		{"client recreated", created.UnixMicro(), created.Add(time.Hour), created.Add(2 * time.Hour), false},
		{"unrecorded, issued after the client", 0, created.Add(time.Hour), created, true},
		{"unrecorded, older than the client", 0, created.Add(time.Hour), created.Add(2 * time.Hour), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTokenHarness(t)
			q := h.p.queries.(*fakeTokenQueries)
			client := q.clients[testClientID]
			client.CreatedAt = pgtype.Timestamptz{Time: tc.clientCreatedAt, Valid: true}
			q.clients[testClientID] = client
			fam := grantFamily()
			fam.ClientCreatedAt = tc.familyInstance
			presented, fid, err := issueRefresh(context.Background(), h.p.kv, fam, RefreshTokenTTL, RefreshTokenTTL)
			if err != nil {
				t.Fatal(err)
			}
			// issueRefresh stamps CreatedAt now; set the issue time under test.
			stored, err := loadFamilyByFID(context.Background(), h.p.kv, fid)
			if err != nil {
				t.Fatal(err)
			}
			stored.CreatedAt = tc.familyCreatedAt
			if err := putFamily(context.Background(), h.p.kv, stored, RefreshTokenTTL); err != nil {
				t.Fatal(err)
			}
			rec := refreshOnce(t, h, presented)
			if got := rec.Code == http.StatusOK; got != tc.ok {
				t.Fatalf("refresh %d %s, want ok=%v", rec.Code, rec.Body.String(), tc.ok)
			}
			if !tc.ok && !auditedReason(h.audit.records, "client_replaced") {
				t.Fatalf("no client_replaced audit: %+v", h.audit.records)
			}
		})
	}
}

// The code exchange records which instance of the client the family was
// issued to.
func TestCodeExchangeRecordsTheClientInstance(t *testing.T) {
	h := newTokenHarness(t)
	q := h.p.queries.(*fakeTokenQueries)
	created := time.Date(2026, 11, 2, 3, 4, 5, 678901000, time.UTC)
	client := q.clients[testClientID]
	client.CreatedAt = pgtype.Timestamptz{Time: created, Valid: true}
	q.clients[testClientID] = client

	form := make(map[string][]string)
	form["grant_type"] = []string{"authorization_code"}
	form["code"] = []string{h.mintTestCode(t, baseAuthCode())}
	form["redirect_uri"] = []string{testRedirect}
	form["code_verifier"] = []string{testVerifier}
	rec := httptest.NewRecorder()
	h.p.HandleToken(rec, tokenReq(form))
	if rec.Code != http.StatusOK {
		t.Fatalf("code exchange %d %s", rec.Code, rec.Body.String())
	}
	var resp tokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	fam, ok := lookupRefresh(context.Background(), h.p.kv, resp.RefreshToken)
	if !ok || fam.ClientCreatedAt != created.UnixMicro() {
		t.Fatalf("family %+v, want ClientCreatedAt %d", fam, created.UnixMicro())
	}

	// The access token names its sign-in and the account by its opaque
	// subject, never by the sequential id.
	claims, _, err := h.p.verifyJWT(context.Background(), resp.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if claims["sid"] != "sid-1" || claims[internalAccountClaim] != "01020304-0506-0708-090a-0b0c0d0e0f10" {
		t.Fatalf("access token claims %v", claims)
	}
	idClaims, _, err := h.p.verifyJWT(context.Background(), resp.IDToken)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]map[string]any{"access": claims, "id": idClaims} {
		if _, ok := c[legacyAccountIDClaim]; ok {
			t.Fatalf("%s token carries the sequential account id: %v", name, c)
		}
	}
}

// PHB-228 / PHB-210 / PHB-278: an access token whose grant no longer stands is
// refused by userinfo and inactive at introspection alike.
func TestAccessTokenStandsAtUserinfoAndIntrospection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(h *endpointHarness)
		reason string
	}{
		{"access removed", func(h *endpointHarness) {
			h.p.access = &fakeOIDCAuthorizer{byClient: map[string]appaccess.Decision{testClientID: {Source: appaccess.SourceManualDeny}}}
		}, "manual_deny"},
		{"consent withdrawn", func(h *endpointHarness) {
			c := h.q.clients[testClientID]
			c.RequireConsent = true
			h.q.clients[testClientID] = c
		}, "consent_withdrawn"},
		{"sign-in revoked", func(h *endpointHarness) {
			h.q.revokedSessions = map[string]bool{"sid-at": true}
		}, "session_revoked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newEndpointHarness(t)
			at := h.mintSessionAccessToken(t, "openid profile", "sid-at")
			tc.setup(h)

			ui := httptest.NewRecorder()
			h.p.HandleUserinfo(ui, userinfoReq(at))
			if ui.Code != http.StatusUnauthorized {
				t.Fatalf("userinfo %d, want 401", ui.Code)
			}
			rec := httptest.NewRecorder()
			h.p.HandleIntrospect(rec, introspectReq(at))
			if body := decodeIntrospection(t, rec); body["active"] != false {
				t.Fatalf("introspection %v, want inactive", body)
			}
			if !auditedReason(h.audit.records, tc.reason) {
				t.Fatalf("no %s audit: %+v", tc.reason, h.audit.records)
			}
		})
	}
	t.Run("standing grant", func(t *testing.T) {
		h := newEndpointHarness(t)
		c := h.q.clients[testClientID]
		c.RequireConsent = true
		h.q.clients[testClientID] = c
		h.q.consent = map[string][]string{"7/" + testClientID: {"openid", "profile"}}
		at := h.mintSessionAccessToken(t, "openid profile", "sid-at")
		ui := httptest.NewRecorder()
		h.p.HandleUserinfo(ui, userinfoReq(at))
		if ui.Code != http.StatusOK {
			t.Fatalf("userinfo %d %s", ui.Code, ui.Body.String())
		}
		rec := httptest.NewRecorder()
		h.p.HandleIntrospect(rec, introspectReq(at))
		if body := decodeIntrospection(t, rec); body["active"] != true {
			t.Fatalf("introspection %v, want active", body)
		}
	})
}

// PHB-278: a disabled client's access tokens read nothing at userinfo.
func TestUserinfoRefusesADisabledClientsToken(t *testing.T) {
	h := newEndpointHarness(t)
	at := h.mintSessionAccessToken(t, "openid profile", "sid-at")
	c := h.q.clients[testClientID]
	c.Disabled = true
	h.q.clients[testClientID] = c
	rec := httptest.NewRecorder()
	h.p.HandleUserinfo(rec, userinfoReq(at))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("userinfo %d, want 401", rec.Code)
	}
}

// PHB-228: a refresh family the next refresh would refuse is inactive at
// introspection, and introspection leaves it in place.
func TestIntrospectionOfARefusedRefreshFamily(t *testing.T) {
	h := newEndpointHarness(t)
	rt, _, err := issueRefresh(context.Background(), h.p.kv, refreshFamily{
		ClientID: testClientID, AccountID: 7, Scope: []string{"openid", "offline_access"},
	}, RefreshTokenTTL, RefreshTokenTTL)
	if err != nil {
		t.Fatal(err)
	}
	h.p.access = &fakeOIDCAuthorizer{byClient: map[string]appaccess.Decision{testClientID: {Source: appaccess.SourceManualDeny}}}
	rec := httptest.NewRecorder()
	h.p.HandleIntrospect(rec, introspectReq(rt))
	if body := decodeIntrospection(t, rec); body["active"] != false {
		t.Fatalf("introspection %v, want inactive", body)
	}
	if _, ok := lookupRefresh(context.Background(), h.p.kv, rt); !ok {
		t.Fatal("introspection revoked the family")
	}
}

// mintSessionAccessToken mints an access token for account 7 on testClientID
// as the token endpoint does now: with its sign-in session and the account's
// opaque reference.
func (h *endpointHarness) mintSessionAccessToken(t *testing.T, scope, sid string) string {
	t.Helper()
	tok, err := h.p.signJWT(context.Background(), map[string]any{
		"iss":                testIssuer,
		"sub":                testSubject,
		"aud":                testIssuer,
		"client_id":          testClientID,
		internalAccountClaim: testSubject,
		"sid":                sid,
		"exp":                time.Now().Add(10 * time.Minute).Unix(),
		"iat":                time.Now().Unix(),
		"jti":                "jti-" + sid,
		"scope":              scope,
	}, "at+jwt")
	if err != nil {
		t.Fatal(err)
	}
	return tok
}
