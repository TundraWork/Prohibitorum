package server

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/contract"
	"prohibitorum/pkg/federation"
	federationoidc "prohibitorum/pkg/federation/providers/oidc"
	sessstore "prohibitorum/pkg/session"
	"prohibitorum/pkg/weberr"
)

const oidcTestCookieName = "prohibitorum_oidc_test"

func (s *Server) oidcDiagnostics() *federationoidc.Diagnostics {
	return federationoidc.NewDiagnostics(s.kvStore, federation.NewSecretStore(s.config.DataEncryptionKeys))
}
func (s *Server) oidcDiagnosticProvider(r *http.Request) (federation.Provider, error) {
	row, err := s.providerStateQ().GetUpstreamIDPBySlugAny(r.Context(), chi.URLParam(r, "slug"))
	if err != nil || row.Protocol != "oidc" {
		return federation.Provider{}, authn.ErrUpstreamIDPNotFound()
	}
	return providerFromDB(row), nil
}
func diagnosticActor(r *http.Request) (federationoidc.DiagnosticActor, error) {
	session := authn.SessionFromContext(r.Context())
	if err := authn.Check(session, contract.AuthRequirement{Kind: contract.AuthAdmin}); err != nil {
		return federationoidc.DiagnosticActor{}, err
	}
	if session.Data == nil || session.Account == nil || session.Data.SessionID == "" {
		return federationoidc.DiagnosticActor{}, authn.ErrFederationStateInvalid()
	}
	return federationoidc.DiagnosticActor{AccountID: session.Account.ID, SessionID: session.Data.SessionID}, nil
}
func (s *Server) diagnosticBrowser(r *http.Request) string {
	if cookie, err := r.Cookie(sessstore.CookieNameFor(s.config, oidcTestCookieName)); err == nil {
		return cookie.Value
	}
	return ""
}
func (s *Server) diagnosticCallback(slug string) string {
	return s.config.PublicOrigins[0] + "/api/prohibitorum/auth/federation/" + url.PathEscape(slug) + "/test/callback"
}
func diagnosticHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
}
func diagnosticEmptyBody(r *http.Request) bool {
	if r.Body == nil {
		return true
	}
	var one [1]byte
	n, err := r.Body.Read(one[:])
	return n == 0 && err == io.EOF
}
func writeDiagnosticError(w http.ResponseWriter, err error) {
	var resolution *federationoidc.DiagnosticResolutionError
	if errors.As(err, &resolution) {
		stage := resolution.Stage
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "upstream_temporarily_unavailable", "requestId": stage.RequestID, "stages": []federationoidc.DiagnosticStage{stage}, "details": map[string]any{"stage": stage.Name, "endpoint": stage.Endpoint, "durationMs": stage.DurationMS, "errorCode": stage.ErrorCode}})
		return
	}
	if errors.Is(err, federationoidc.ErrDiagnosticUnavailable) {
		writeAuthErr(w, authn.ErrFederationStateInvalid())
		return
	}
	// Upstream error strings may include response bodies or credentials.
	writeAuthErr(w, authn.ErrUpstreamTemporarilyUnavailable())
}
func (s *Server) handleOIDCEffectiveConfigHTTP(w http.ResponseWriter, r *http.Request) {
	diagnosticHeaders(w)
	// The admin route gate has already admitted the caller (a browser session
	// or a PAT); this read needs only the account for its rate limit, unlike
	// the connection tests, which bind to the browser session.
	sess := authn.SessionFromContext(r.Context())
	if s.rateLimit(w, r, "oidc-effective:"+strconv.Itoa(int(sess.Account.ID)), 20, time.Minute) {
		return
	}
	provider, err := s.oidcDiagnosticProvider(r)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	if err := (federationoidc.Definition{}).ValidateConfig(provider.Config); err != nil {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	var config federationoidc.Config
	_ = json.Unmarshal(provider.Config, &config)
	begin := time.Now()
	resolved, err := federationoidc.ResolveConfig(r.Context(), config)
	if err != nil {
		writeDiagnosticError(w, &federationoidc.DiagnosticResolutionError{Stage: federationoidc.DiagnosticStage{Name: "discovery", Status: "failed", DurationMS: time.Since(begin).Milliseconds(), Endpoint: federationoidc.DiagnosticEndpoint(config.IssuerURL), ErrorCode: "discovery_failed", RequestID: weberr.RequestIDFromContext(r.Context())}})
		return
	}
	values := map[string]any{"issuer": resolved.Issuer, "authorizationEndpoint": resolved.AuthorizationEndpoint, "tokenEndpoint": resolved.TokenEndpoint, "userinfoEndpoint": resolved.UserInfoEndpoint, "jwksEndpoint": resolved.JWKSEndpoint, "tokenAuthMethod": resolved.TokenAuthMethod, "pkceMethod": resolved.PKCEMethod, "responseType": resolved.ResponseType, "scopes": resolved.Scopes}
	fields := map[string]any{}
	for name, value := range values {
		fields[name] = map[string]any{"value": value, "source": resolved.Sources[name]}
	}
	writeJSON(w, map[string]any{"mode": config.ConfigurationMode, "fetchedAt": resolved.FetchedAt, "fields": fields, "callbackUrl": s.diagnosticCallback(provider.Slug)})
}
func (s *Server) handleOIDCTestStartHTTP(w http.ResponseWriter, r *http.Request) {
	diagnosticHeaders(w)
	actor, err := diagnosticActor(r)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	if !diagnosticEmptyBody(r) {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if s.rateLimit(w, r, "oidc-test:"+strconv.Itoa(int(actor.AccountID)), 6, time.Minute) {
		return
	}
	provider, err := s.oidcDiagnosticProvider(r)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	browser := s.diagnosticBrowser(r)
	if !federationoidc.ValidDiagnosticID(browser) {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			writeDiagnosticError(w, err)
			return
		}
		browser = base64.RawURLEncoding.EncodeToString(raw[:])
	}
	result, err := s.oidcDiagnostics().Start(r.Context(), provider, actor, browser, s.diagnosticCallback(provider.Slug), weberr.RequestIDFromContext(r.Context()))
	if err != nil {
		writeDiagnosticError(w, err)
		return
	}
	cookie := sessstore.FedStateCookie(s.config, r, browser)
	cookie.Name = sessstore.CookieNameFor(s.config, oidcTestCookieName)
	cookie.MaxAge = int(federationoidc.DiagnosticTTL.Seconds())
	http.SetCookie(w, cookie)
	writeJSON(w, result)
}
func (s *Server) handleOIDCTestCallbackHTTP(w http.ResponseWriter, r *http.Request) {
	diagnosticHeaders(w)
	// An implicit-flow response arrives with its parameters in the fragment;
	// see handleFederationCallbackHTTP. Only a provider configured for an
	// implicit response gets the relay page.
	if r.URL.RawQuery == "" {
		if provider, err := s.oidcDiagnosticProvider(r); err == nil && (federationoidc.Definition{}).RelaysFragment(provider) {
			writeFragmentRelay(w)
			return
		}
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	// Providers append their own parameters (Google adds scope, authuser and
	// prompt), so only the parameters read here must appear at most once.
	// access_token is read only to reject duplicates: the connection test
	// keeps no front-channel token, so its userinfo stage cannot run for the
	// id_token token response.
	for _, key := range []string{"state", "code", "error", "error_description", "iss", "id_token", "access_token"} {
		if len(q[key]) > 1 {
			writeAuthErr(w, authn.ErrBadRequest())
			return
		}
	}
	if (q.Get("code") == "" && q.Get("id_token") == "") == (q.Get("error") == "") {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	id := q.Get("state")
	slug := chi.URLParam(r, "slug")
	// error_description is front-channel redirect text, not a token endpoint
	// body; the diagnostics result may quote it to the administrator. The
	// access token goes to the connection test only (held in its own bounded
	// record until Complete); it is never echoed back.
	if err := s.oidcDiagnostics().Callback(r.Context(), id, slug, s.diagnosticBrowser(r), q.Get("code"), q.Get("error"), q.Get("error_description"), q.Get("iss"), q.Get("id_token"), q.Get("access_token"), weberr.RequestIDFromContext(r.Context())); err != nil {
		writeDiagnosticError(w, err)
		return
	}
	http.Redirect(w, r, "/admin/identity-providers/"+url.PathEscape(slug)+"?test="+url.QueryEscape(id), http.StatusFound)
}
func (s *Server) handleOIDCTestGetHTTP(w http.ResponseWriter, r *http.Request) {
	diagnosticHeaders(w)
	actor, err := diagnosticActor(r)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	result, err := s.oidcDiagnostics().Get(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "slug"), s.diagnosticBrowser(r), actor)
	if err != nil {
		writeDiagnosticError(w, err)
		return
	}
	writeJSON(w, result)
}
func (s *Server) handleOIDCTestLatestHTTP(w http.ResponseWriter, r *http.Request) {
	diagnosticHeaders(w)
	if _, err := diagnosticActor(r); err != nil {
		writeAuthErr(w, err)
		return
	}
	provider, err := s.oidcDiagnosticProvider(r)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	latest, err := s.oidcDiagnostics().Latest(r.Context(), provider)
	if err != nil {
		writeDiagnosticError(w, err)
		return
	}
	writeJSON(w, map[string]any{"latest": latest})
}
func (s *Server) handleOIDCTestCompleteHTTP(w http.ResponseWriter, r *http.Request) {
	diagnosticHeaders(w)
	actor, err := diagnosticActor(r)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	if !diagnosticEmptyBody(r) {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	provider, err := s.oidcDiagnosticProvider(r)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	result, err := s.oidcDiagnostics().Complete(r.Context(), chi.URLParam(r, "id"), provider, s.diagnosticBrowser(r), actor, weberr.RequestIDFromContext(r.Context()))
	if err != nil {
		writeDiagnosticError(w, err)
		return
	}
	writeJSON(w, result)
}
