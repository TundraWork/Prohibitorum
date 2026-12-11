package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"

	"prohibitorum/pkg/credential/pat"
	"prohibitorum/pkg/db"
)

const boundPATID int32 = 91

// patBoundCode is a valid PAT-mode authorization code: no session, amr "pat".
func patBoundCode() authCode {
	ac := baseAuthCode()
	ac.SessionID = ""
	ac.ACR = ""
	ac.AMR = []string{"pat"}
	ac.PATID = boundPATID
	return ac
}

func (h *tokenHarness) fakeQueries() *fakeTokenQueries { return h.p.queries.(*fakeTokenQueries) }

func (h *tokenHarness) livePAT(access pat.Access) {
	h.fakeQueries().pat = db.PersonalAccessToken{ID: boundPATID, AccountID: 42, Access: string(access)}
}

func auditHasReason(h *tokenHarness, reason string) bool {
	for _, r := range h.audit.records {
		if r.Detail["reason"] == reason {
			return true
		}
	}
	return false
}

func TestTokenExchange_PATBound(t *testing.T) {
	h := newTokenHarness(t)
	h.livePAT(pat.AccessAllApps)
	ac := patBoundCode()
	code := h.mintTestCode(t, ac)

	rec := httptest.NewRecorder()
	h.p.HandleToken(rec, tokenReq(codeExchangeForm(code, testVerifier, testRedirect)))
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var resp tokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	claims, _, err := h.p.verifyJWT(context.Background(), resp.IDToken)
	if err != nil {
		t.Fatalf("verify id token: %v", err)
	}
	if amr, _ := claims["amr"].([]any); len(amr) != 1 || amr[0] != "pat" {
		t.Fatalf("amr = %v, want [pat]", claims["amr"])
	}
	if got := int64(claims["auth_time"].(float64)); got != ac.AuthTime.Unix() {
		t.Fatalf("auth_time = %d, want %d", got, ac.AuthTime.Unix())
	}
	if _, ok := claims["sid"]; ok {
		t.Fatalf("id token carries sid %v", claims["sid"])
	}
	if _, ok := claims["acr"]; ok {
		t.Fatalf("id token carries acr %v", claims["acr"])
	}
	fam, ok := lookupRefresh(context.Background(), h.p.kv, resp.RefreshToken)
	if !ok {
		t.Fatal("refresh family should exist")
	}
	if fam.PATID != boundPATID {
		t.Fatalf("family PATID = %d, want %d", fam.PATID, boundPATID)
	}
}

func TestTokenExchange_PATRevoked(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(q *fakeTokenQueries)
		wantStatus int
		wantCode   string
		wantReason string
	}{
		{"revoked", func(q *fakeTokenQueries) { q.patErr = pgx.ErrNoRows }, http.StatusBadRequest, errCodeInvalidGrant, "pat_revoked"},
		{"another owner", func(q *fakeTokenQueries) { q.pat.AccountID = 43 }, http.StatusBadRequest, errCodeInvalidGrant, "pat_revoked"},
		{"app no longer granted", func(q *fakeTokenQueries) { q.pat.Access = string(pat.AccessSelectedApps) }, http.StatusBadRequest, errCodeInvalidGrant, "pat_app_not_granted"},
		{"database error", func(q *fakeTokenQueries) { q.patErr = errors.New("boom") }, http.StatusInternalServerError, errCodeServerError, ""},
		{"grant lookup error", func(q *fakeTokenQueries) {
			q.pat.Access = string(pat.AccessSelectedApps)
			q.patGrantsErr = errors.New("boom")
		}, http.StatusInternalServerError, errCodeServerError, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newTokenHarness(t)
			h.livePAT(pat.AccessAllApps)
			tc.setup(h.fakeQueries())
			code := h.mintTestCode(t, patBoundCode())

			rec := httptest.NewRecorder()
			h.p.HandleToken(rec, tokenReq(codeExchangeForm(code, testVerifier, testRedirect)))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := decodeError(t, rec); got != tc.wantCode {
				t.Fatalf("error = %q, want %q", got, tc.wantCode)
			}
			if tc.wantReason != "" && !auditHasReason(h, tc.wantReason) {
				t.Fatalf("no audit record with reason %q", tc.wantReason)
			}
		})
	}
}

func patBoundFamily() refreshFamily {
	fam := grantFamily()
	fam.SessionID = ""
	fam.ACR = ""
	fam.AMR = []string{"pat"}
	fam.PATID = boundPATID
	return fam
}

func TestRefresh_PATRevoked(t *testing.T) {
	t.Run("revoked token revokes the family", func(t *testing.T) {
		h := newTokenHarness(t)
		h.fakeQueries().patErr = pgx.ErrNoRows
		presented, _, err := issueRefresh(context.Background(), h.p.kv, patBoundFamily(), RefreshTokenTTL, RefreshTokenTTL)
		if err != nil {
			t.Fatalf("issueRefresh: %v", err)
		}
		rec := httptest.NewRecorder()
		h.p.HandleToken(rec, tokenReq(refreshForm(presented)))
		if rec.Code != http.StatusBadRequest || decodeError(t, rec) != errCodeInvalidGrant {
			t.Fatalf("want 400 invalid_grant, got %d (%s)", rec.Code, rec.Body.String())
		}
		if !auditHasReason(h, "pat_revoked") {
			t.Fatal("expected a pat_revoked audit record")
		}
		if _, ok := lookupRefresh(context.Background(), h.p.kv, presented); ok {
			t.Fatal("family should be revoked")
		}
	})
	t.Run("database error keeps the family", func(t *testing.T) {
		h := newTokenHarness(t)
		h.fakeQueries().patErr = errors.New("boom")
		presented, _, err := issueRefresh(context.Background(), h.p.kv, patBoundFamily(), RefreshTokenTTL, RefreshTokenTTL)
		if err != nil {
			t.Fatalf("issueRefresh: %v", err)
		}
		rec := httptest.NewRecorder()
		h.p.HandleToken(rec, tokenReq(refreshForm(presented)))
		if rec.Code != http.StatusInternalServerError || decodeError(t, rec) != errCodeServerError {
			t.Fatalf("want 500 server_error, got %d (%s)", rec.Code, rec.Body.String())
		}
		if _, ok := lookupRefresh(context.Background(), h.p.kv, presented); !ok {
			t.Fatal("family should be preserved")
		}
	})
	t.Run("live token refreshes", func(t *testing.T) {
		h := newTokenHarness(t)
		h.livePAT(pat.AccessAllApps)
		presented, _, err := issueRefresh(context.Background(), h.p.kv, patBoundFamily(), RefreshTokenTTL, RefreshTokenTTL)
		if err != nil {
			t.Fatalf("issueRefresh: %v", err)
		}
		rec := httptest.NewRecorder()
		h.p.HandleToken(rec, tokenReq(refreshForm(presented)))
		if rec.Code != http.StatusOK {
			t.Fatalf("want 200, got %d (%s)", rec.Code, rec.Body.String())
		}
		var resp tokenResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		claims, _, err := h.p.verifyJWT(context.Background(), resp.IDToken)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		if _, ok := claims["sid"]; ok {
			t.Fatalf("refreshed id token carries sid %v", claims["sid"])
		}
	})
}

func TestRefresh_FamilyWithoutPATUnchanged(t *testing.T) {
	h := newTokenHarness(t)
	raw := []byte(`{"version":1,"client_id":"cid","account_id":42,"session_id":"sid-refresh","scope":["openid","offline_access"],"amr":["webauthn"]}`)
	var fam refreshFamily
	if err := json.Unmarshal(raw, &fam); err != nil {
		t.Fatal(err)
	}
	fam.Version = refreshFamilyVersion
	presented, _, err := issueRefresh(context.Background(), h.p.kv, fam, RefreshTokenTTL, RefreshTokenTTL)
	if err != nil {
		t.Fatalf("issueRefresh: %v", err)
	}
	rec := httptest.NewRecorder()
	h.p.HandleToken(rec, tokenReq(refreshForm(presented)))
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if n := h.fakeQueries().patLookups; n != 0 {
		t.Fatalf("GetLivePATByID called %d times for a family without a PAT", n)
	}
}
