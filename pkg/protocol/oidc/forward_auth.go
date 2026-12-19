package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/credential/pat"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
	"prohibitorum/pkg/weberr"
)

const ForwardAuthPathPrefix = "/.prohibitorum-forward-auth"
const forwardAuthCookieBase = "prohibitorum_forward_auth"

// faSession is the payload stored in KV for a forward-auth session cookie. It
// stands only while everything it was minted from still does: the
// Prohibitorum session that signed in (revoking it, by sign-out, by the
// account's session list or by an account-wide revocation, ends this one too),
// and the application instance and host it was minted for (an application
// deleted and created again under the same client_id, or moved to another
// host, starts without the old sessions).
type faSession struct {
	AccountID int32  `json:"account_id"`
	ClientID  string `json:"client_id"`
	SessionID string `json:"session_id"`
	// ClientCreatedAt is oidc_client.created_at in microseconds, which tells
	// one application instance from a later one with the same client_id.
	ClientCreatedAt int64  `json:"client_created_at"`
	Host            string `json:"host"`
	raw             string // exact stored bytes for renewal; never serialized
}

// faClientInstance identifies a forward-auth application instance for
// faSession.ClientCreatedAt.
func faClientInstance(client db.GetForwardAuthClientByHostRow) int64 {
	return client.CreatedAt.Time.UnixMicro()
}

// mintedFor reports whether the session was minted for this instance of the
// application on this host.
func (s *faSession) mintedFor(client db.GetForwardAuthClientByHostRow, host string) bool {
	return s.ClientID == client.ClientID && s.ClientCreatedAt == faClientInstance(client) && s.Host == host && s.SessionID != ""
}

// faSessionKey stores a forward-auth session under the digest of its cookie
// token (kv.TokenKey): reading the store yields no usable cookie.
func faSessionKey(token string) string { return kv.TokenKey("fa:session:", token) }

// mintFASession stores a forward-auth session in KV and returns the opaque token.
func mintFASession(ctx context.Context, store kv.Store, s faSession, ttl time.Duration) (string, error) {
	tok, err := faRandToken()
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	if err := store.SetEx(ctx, faSessionKey(tok), string(payload), ttl); err != nil {
		return "", err
	}
	return tok, nil
}

// loadFASession retrieves a forward-auth session from KV. Returns nil when the
// token is absent, expired, or malformed.
func loadFASession(ctx context.Context, store kv.Store, token string) *faSession {
	if token == "" {
		return nil
	}
	raw, err := store.Get(ctx, faSessionKey(token))
	if err != nil {
		return nil
	}
	return parseFASession(raw)
}

// parseFASession decodes a stored forward-auth session. Returns nil when raw
// is empty or malformed.
func parseFASession(raw string) *faSession {
	if raw == "" {
		return nil
	}
	var s faSession
	if json.Unmarshal([]byte(raw), &s) != nil {
		return nil
	}
	s.raw = raw
	return &s
}

// renewFASession slides the lifetime only near expiry. The caller must first
// authorize the account for the application. Keep the token stable so concurrent
// requests and sign-out still address one session; CAS never recreates a key
// removed by sign-out or expiry. Preserve old payloads byte-for-byte.
func renewFASession(ctx context.Context, store kv.Store, token string, s *faSession, ttl time.Duration) (bool, error) {
	remaining, err := store.TTL(ctx, faSessionKey(token))
	if err != nil {
		return false, err
	}
	if remaining == -2 {
		return false, kv.ErrKeyNotFound
	}
	if remaining >= 0 && time.Duration(remaining)*time.Second > ttl/4 {
		return false, nil
	}
	renewed, err := store.CompareAndSwap(ctx, faSessionKey(token), s.raw, s.raw, ttl)
	if err != nil {
		return false, err
	}
	if !renewed {
		return false, kv.ErrKeyNotFound
	}
	return true, nil
}

// faState is the payload stored in KV for a single-use OAuth2 state parameter,
// carrying the original request URL plus the PKCE verifier.
//
// BrowserHash binds the flow to the browser verify redirected: the SHA-256 of
// the login-binding cookie verify set beside the redirect. The callback URL
// carries the code and the state, so anyone it reaches (a shared link, a
// Referer, a log) could otherwise finish the sign-in in their own browser.
type faState struct {
	OriginalURL string `json:"original_url"`
	ClientID    string `json:"client_id"`
	Verifier    string `json:"verifier"`
	BrowserHash string `json:"browser_hash"`
	// BindingSecure records which name verify gave the binding cookie: the
	// callback reads that name alone, so an unprefixed cookie a sibling host
	// planted cannot stand in for a __Host- one.
	BindingSecure bool `json:"binding_secure"`
}

// faBindingCookieBase names the cookie that binds a forward-auth login to the
// browser that started it (faState.BrowserHash). It is host-only on the
// protected host, like the session cookie, and lives as long as a state.
const faBindingCookieBase = "prohibitorum_forward_auth_login"

// faStateTTL bounds a forward-auth login from verify's redirect to the
// callback, and with it the binding cookie.
const faStateTTL = 5 * time.Minute

func faBindingCookieName(secure bool) string {
	if secure {
		return "__Host-" + faBindingCookieBase
	}
	return faBindingCookieBase
}

func faBindingHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// faBindingCookie returns the login-binding cookie for this browser: the one
// it already holds, so logins started side by side (a page and its requests,
// two tabs) share one value rather than each replacing the other's, or a
// fresh random value.
func faBindingCookie(r *http.Request, secure bool) (*http.Cookie, error) {
	value := ""
	if c, err := r.Cookie(faBindingCookieName(secure)); err == nil && len(c.Value) == 43 {
		value = c.Value
	} else {
		v, err := faRandToken()
		if err != nil {
			return nil, err
		}
		value = v
	}
	return &http.Cookie{
		Name:     faBindingCookieName(secure),
		Value:    value,
		Path:     "/",
		MaxAge:   int(faStateTTL / time.Second),
		HttpOnly: true,
		Secure:   secure,
		// Lax is sent on the top-level navigation from the IdP back to the
		// callback, which is the one request that reads it.
		SameSite: http.SameSiteLaxMode,
	}, nil
}

func faStateKey(id string) string { return "fa:state:" + id }

// mintFAState stores a single-use forward-auth state in KV and returns the
// opaque state ID.
func mintFAState(ctx context.Context, store kv.Store, s faState, ttl time.Duration) (string, error) {
	id, err := faRandToken()
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	if err := store.SetEx(ctx, faStateKey(id), string(payload), ttl); err != nil {
		return "", err
	}
	return id, nil
}

// popFAState atomically retrieves and removes a forward-auth state from KV,
// enforcing single-use. Returns nil when the state is absent or malformed.
func popFAState(ctx context.Context, store kv.Store, id string) *faState {
	if id == "" {
		return nil
	}
	raw, err := store.Pop(ctx, faStateKey(id))
	if err != nil || raw == "" {
		return nil
	}
	var s faState
	if json.Unmarshal([]byte(raw), &s) != nil {
		return nil
	}
	return &s
}

// faSignOut is the payload stored in KV for a single-use sign-out pass: the
// account whose app session the protected-domain sign_out ended. sso-logout
// ends the SSO session without asking only for a pass naming its account.
type faSignOut struct {
	AccountID int32 `json:"account_id"`
}

func faSignOutKey(token string) string { return kv.TokenKey("fa:signout:", token) }

// faSignOutTTL bounds a sign-out pass; the browser follows the redirect that
// carries it at once.
const faSignOutTTL = 2 * time.Minute

// mintFASignOut stores a single-use sign-out pass for accountID in KV and
// returns the opaque token.
func mintFASignOut(ctx context.Context, store kv.Store, accountID int32) (string, error) {
	tok, err := faRandToken()
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(faSignOut{AccountID: accountID})
	if err != nil {
		return "", err
	}
	if err := store.SetEx(ctx, faSignOutKey(tok), string(payload), faSignOutTTL); err != nil {
		return "", err
	}
	return tok, nil
}

// ConsumeForwardAuthSignOut atomically retrieves and removes the sign-out pass
// HandleForwardAuthSignOut minted, enforcing single use, and returns the
// account it names. ok is false when token is empty, unknown, expired or
// malformed.
func (p *Provider) ConsumeForwardAuthSignOut(ctx context.Context, token string) (accountID int32, ok bool) {
	if token == "" {
		return 0, false
	}
	raw, err := p.kv.Pop(ctx, faSignOutKey(token))
	if err != nil || raw == "" {
		return 0, false
	}
	var s faSignOut
	if json.Unmarshal([]byte(raw), &s) != nil {
		return 0, false
	}
	return s.AccountID, true
}

// faRandToken returns 32 bytes of cryptographic randomness encoded as
// base64url without padding — the same approach used by mintCode in codes.go.
func faRandToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// ForwardAuthCallbackURI returns the fixed callback redirect_uri for a
// forward-auth app on host. The /oauth/authorize exact-match guard depends on
// this exact value, so it is derived in one place and reused by create + edit.
func ForwardAuthCallbackURI(host string) string {
	return "https://" + host + ForwardAuthPathPrefix + "/callback"
}

// RegisterForwardAuthApp provisions the backing OIDC client for a Traefik
// ForwardAuth application: a public (PKCE, no secret) client with
// require_consent=false, scopes "openid email groups", and the fixed
// forward-auth callback redirect_uri, then flags it as forward-auth + host.
// Shared by the `forward-auth-app create` CLI and the admin HTTP handler so the
// FA client shape has a single source of truth. Returns the inserted client row
// (before the forward-auth flag/host are set — callers that need the FA columns
// should re-read or build the view from the known host).
// Note: this performs two writes (insert + flag/host) without a wrapping
// transaction — a partial failure leaves a non-forward-auth client that the
// admin can delete and recreate. Pass a tx-backed Querier if atomicity matters.
// host is stored in its canonical form; one that is not a DNS name fails with
// ErrInvalidForwardAuthHost before anything is written.
func RegisterForwardAuthApp(ctx context.Context, q db.Querier, clientID, host, displayName string) (db.OidcClient, error) {
	host, ok := CanonicalForwardAuthHost(host)
	if !ok {
		return db.OidcClient{}, ErrInvalidForwardAuthHost
	}
	params, _, err := BuildClientParams(ClientOptions{
		ClientID:               clientID,
		DisplayName:            displayName,
		RedirectURIs:           []string{ForwardAuthCallbackURI(host)},
		PostLogoutRedirectURIs: []string{},
		Scopes:                 []string{"openid", "email", "groups"},
		Public:                 true,
		RequireConsent:         false,
		RequirePKCE:            true,
	})
	if err != nil {
		return db.OidcClient{}, err
	}
	c, err := q.InsertOIDCClient(ctx, params)
	if err != nil {
		return db.OidcClient{}, err
	}
	if err := q.SetForwardAuthConfig(ctx, db.SetForwardAuthConfigParams{
		ClientID:           clientID,
		ForwardAuthEnabled: true,
		ForwardAuthHost:    pgtype.Text{String: host, Valid: true},
	}); err != nil {
		return db.OidcClient{}, err
	}
	// SetForwardAuthConfig persists the forward-auth compatibility default.
	c.PrincipalSource = PrincipalSourceUsername
	return c, nil
}

// pkceChallengeS256 computes the RFC 7636 S256 code challenge for a verifier.
// The vector in Appendix B:
//
//	verifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
//	challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
func pkceChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// faCookieName returns the cookie name for forward-auth. When secure is true
// the __Host- prefix is used (host-only binding per RFC 6265bis).
func faCookieName(secure bool) string {
	if secure {
		return "__Host-" + forwardAuthCookieBase
	}
	return forwardAuthCookieBase
}

// faCookie builds a forward-auth session cookie. When secure is true the
// __Host- prefix and Secure flag are set; Domain is always empty (host-only).
func faCookie(secure bool, token string) *http.Cookie {
	return &http.Cookie{
		Name:     faCookieName(secure),
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		// Domain intentionally omitted for host-only binding.
	}
}

// writeIdentityHeaders sets the Traefik/nginx ForwardAuth identity headers on w.
// ALL headers are emitted unconditionally — even when empty — so a downstream
// Traefik authResponseHeaders config overwrites (or clears) any client-supplied
// copy, preventing identity spoofing.
func writeIdentityHeaders(w http.ResponseWriter, user, name, email string, groups []string) {
	w.Header().Set("Remote-User", user)
	w.Header().Set("Remote-Name", name)
	w.Header().Set("Remote-Email", email)
	w.Header().Set("Remote-Groups", strings.Join(groups, ","))
}

// forwardAuthReturnURL rebuilds the address a browser returns to after login
// from verify's X-Forwarded-Uri. host is the registered X-Forwarded-Host and
// stays the host: uri must be a path ("/…") or empty (the application's root),
// since anything else (".evil.example", "@evil.example", an absolute URL) would
// extend or replace it, and is refused. The scheme is always https, whatever
// X-Forwarded-Proto says: the callback only runs on https
// (ForwardAuthCallbackURI), so an http return would never carry the Secure
// session cookie and would loop back to login. The result is concatenated, not
// re-serialized, so uri's escaping reaches the browser as the proxy sent it.
func forwardAuthReturnURL(host, uri string) (string, bool) {
	if uri == "" {
		uri = "/"
	} else if !strings.HasPrefix(uri, "/") {
		return "", false
	}
	return "https://" + host + uri, true
}

// HandleForwardAuthVerify is the Traefik ForwardAuth target. Traefik forwards
// X-Forwarded-* + the original (protected-domain) cookies. 200 = allow (+
// identity headers); 302 = bootstrap auth via /oauth/authorize; 400 = the
// X-Forwarded-Uri of a request bound for login is not a path; 403 = the host
// is not a registered forward-auth app.
func (p *Provider) HandleForwardAuthVerify(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// Every spelling of a name the proxy may forward (case, trailing dot,
	// port) reaches the one application stored under its canonical form.
	host, hostOK := forwardAuthRequestHost(r.Header.Get("X-Forwarded-Host"))
	proto := r.Header.Get("X-Forwarded-Proto")
	if proto == "" {
		proto = "https"
	}
	if !hostOK {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	client, err := p.queries.GetForwardAuthClientByHost(ctx, pgtype.Text{String: host, Valid: true})
	if err != nil || client.Disabled {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	secure := proto == "https"

	// Authorization belongs to the protected application. Only the dedicated
	// PAT header selects API mode, including an empty or malformed header:
	// those requests must never fall back to a browser cookie or login redirect.
	if values, present := r.Header[http.CanonicalHeaderKey(pat.HeaderName)]; present {
		raw, perr := pat.ParseHeader(values)
		if perr != nil {
			writeBearerError(w, r, http.StatusUnauthorized, "invalid token")
			return
		}
		p.verifyForwardAuthPAT(w, r, raw, client)
		return
	}

	if p.verifyForwardAuthCookie(w, r, client, host, secure) {
		return
	}

	original, ok := forwardAuthReturnURL(host, r.Header.Get("X-Forwarded-Uri"))
	if !ok {
		http.Error(w, "invalid X-Forwarded-Uri", http.StatusBadRequest)
		return
	}
	verifier, verr := faRandToken()
	if verr != nil {
		requestID := weberr.RequestIDFromContext(ctx)
		slog.Warn("forward-auth: state token generation failed", "request_id", requestID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	binding, berr := faBindingCookie(r, secure)
	if berr != nil {
		requestID := weberr.RequestIDFromContext(ctx)
		slog.Warn("forward-auth: login binding generation failed", "request_id", requestID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	stateID, serr := mintFAState(ctx, p.kv, faState{
		OriginalURL: original, ClientID: client.ClientID, Verifier: verifier,
		BrowserHash: faBindingHash(binding.Value), BindingSecure: secure,
	}, faStateTTL)
	if serr != nil {
		requestID := weberr.RequestIDFromContext(ctx)
		slog.Warn("forward-auth: state mint failed", "request_id", requestID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	redirectURI := ForwardAuthCallbackURI(host)
	q := url.Values{}
	q.Set("client_id", client.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", "openid email groups")
	q.Set("code_challenge", pkceChallengeS256(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("state", stateID)
	// Traefik passes a non-2xx answer's headers, this cookie included, to the
	// browser along with the redirect.
	http.SetCookie(w, binding)
	http.Redirect(w, r, p.cfg.OIDC.Issuer+"/oauth/authorize?"+q.Encode(), http.StatusFound)
}

// verifyForwardAuthCookie answers verify from the per-domain session cookie
// when it holds a session that still stands for this application, and reports
// whether it wrote a response. false means verify starts a new login.
func (p *Provider) verifyForwardAuthCookie(w http.ResponseWriter, r *http.Request, client db.GetForwardAuthClientByHostRow, host string, secure bool) bool {
	ctx := r.Context()
	c, err := r.Cookie(faCookieName(secure))
	if err != nil {
		return false
	}
	sess := loadFASession(ctx, p.kv, c.Value)
	if sess == nil || !sess.mintedFor(client, host) {
		return false
	}
	if live, liveErr := p.signInSessionLive(ctx, sess.SessionID); liveErr != nil {
		http.Error(w, "session unavailable", http.StatusServiceUnavailable)
		return true
	} else if !live {
		// The sign-in this session came from was revoked: drop it and
		// start a new login, which needs a live Prohibitorum session.
		_, _ = p.kv.Pop(ctx, faSessionKey(c.Value))
		acctID := sess.AccountID
		audit.RecordOrLog(ctx, p.audit, audit.Record{
			AccountID: &acctID, Factor: audit.FactorOIDCClient, Event: audit.EventFail,
			Detail: map[string]any{"reason": "session_revoked", "client_id": client.ClientID, "principal_kind": "session"},
		})
		return false
	}
	decision, accessErr := p.evaluateOIDCAccess(ctx, sess.AccountID, client.ClientID)
	denyReason := "access_evaluation_failed"
	if accessErr == nil && decision.Allowed {
		if acct, accountErr := p.queries.GetAccountByID(ctx, sess.AccountID); accountErr == nil && !acct.Disabled {
			if p.maintenanceDenies(ctx, acct) {
				http.Error(w, "service under maintenance", http.StatusServiceUnavailable)
				return true
			}
			remoteUser, principalErr := resolvePrincipal(ctx, p.queries, acct, forwardAuthPrincipalSource(client.PrincipalSource))
			if principalErr != nil {
				acctID := acct.ID
				audit.RecordOrLog(ctx, p.audit, audit.Record{
					AccountID: &acctID, Factor: audit.FactorOIDCClient, Event: audit.EventAccessDenied,
					Detail: map[string]any{"reason": "principal_unavailable", "client_id": client.ClientID, "principal_kind": "session", "principal_source": forwardAuthPrincipalSource(client.PrincipalSource)},
				})
				http.Error(w, "forbidden", http.StatusForbidden)
				return true
			}
			renewed, err := renewFASession(ctx, p.kv, c.Value, sess, p.cfg.ForwardAuth.SessionTTL)
			if err != nil {
				// No successful authorization response or cookie if renewal
				// raced with deletion, expiry, or an unavailable store.
				http.Error(w, "session unavailable", http.StatusServiceUnavailable)
				return true
			}
			if renewed {
				http.SetCookie(w, faCookie(secure, c.Value))
			}
			writeIdentityHeaders(w, remoteUser, acct.DisplayName, p.accountEmail(ctx, acct.ID), decision.ExposedGroupSlugs())
			w.WriteHeader(http.StatusOK)
			return true
		}
		denyReason = "account_unavailable"
	} else if accessErr == nil {
		denyReason = appAccessAuditReason(decision.Source)
	}
	// Session was valid but policy or account state denied access.
	// Emit before falling through to the 302 login redirect.
	acctID := sess.AccountID
	audit.RecordOrLog(ctx, p.audit, audit.Record{
		AccountID: &acctID,
		Factor:    audit.FactorOIDCClient,
		Event:     audit.EventAccessDenied,
		Detail: map[string]any{
			"reason":         denyReason,
			"client_id":      client.ClientID,
			"principal_kind": "session",
		},
	})
	return false
}

// signInSessionLive reports whether the Prohibitorum session sessionID has not
// been revoked. A session that merely expired still counts: what was minted
// from it lives out its own lifetime, but a sign-out or a revocation ends it.
// The row is the record every revocation stamps, read by its key.
func (p *Provider) signInSessionLive(ctx context.Context, sessionID string) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	_, err := p.queries.GetSession(ctx, sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// HandleForwardAuthCallback is reached on the protected domain via the
// operator-routed ForwardAuthPathPrefix. It redeems the OIDC code IN-PROCESS
// (consumeCode — no token round-trip), verifies PKCE + the flow binding, mints
// the per-domain forward-auth session, sets the host-only cookie, and 302s to
// the original URL carried in the single-use state.
func (p *Provider) HandleForwardAuthCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	code := r.URL.Query().Get("code")
	stateID := r.URL.Query().Get("state")

	st := popFAState(ctx, p.kv, stateID)
	if st != nil && !faStateFromThisBrowser(r, st) {
		// The state is spent either way: a link that reached another browser
		// must not stay usable for a second try.
		audit.RecordOrLog(ctx, p.audit, audit.Record{
			Factor: audit.FactorOIDCClient,
			Event:  audit.EventFail,
			Detail: map[string]any{"reason": "browser_mismatch", "client_id": st.ClientID},
		})
		p.redirectToErrorPage(w, r, errCodeServerError)
		return
	}
	if st == nil || code == "" {
		audit.RecordOrLog(ctx, p.audit, audit.Record{
			Factor: audit.FactorOIDCClient,
			Event:  audit.EventFail,
			Detail: map[string]any{"reason": "invalid_state"},
		})
		p.redirectToErrorPage(w, r, errCodeServerError)
		return
	}
	ac, err := consumeCode(ctx, p.kv, code)
	if err != nil {
		audit.RecordOrLog(ctx, p.audit, audit.Record{
			Factor: audit.FactorOIDCClient,
			Event:  audit.EventFail,
			Detail: map[string]any{"reason": "invalid_code", "client_id": st.ClientID},
		})
		p.redirectToErrorPage(w, r, errCodeServerError)
		return
	}
	// A code issued to a personal access token is bound to that token; the
	// gateway session it would mint is not.
	if ac.PATID != 0 {
		acctID := ac.AccountID
		audit.RecordOrLog(ctx, p.audit, audit.Record{
			AccountID: &acctID,
			Factor:    audit.FactorOIDCClient,
			Event:     audit.EventFail,
			Detail:    map[string]any{"reason": "pat_code", "client_id": st.ClientID, "pat_id": ac.PATID},
		})
		p.redirectToErrorPage(w, r, errCodeServerError)
		return
	}
	expectedRedirect := schemeOf(r) + "://" + hostOf(r) + ForwardAuthPathPrefix + "/callback"
	if ac.ClientID != st.ClientID || !verifyPKCE(st.Verifier, ac.CodeChallenge) || ac.RedirectURI != expectedRedirect {
		audit.RecordOrLog(ctx, p.audit, audit.Record{
			Factor: audit.FactorOIDCClient,
			Event:  audit.EventFail,
			Detail: map[string]any{"reason": "callback_mismatch", "client_id": st.ClientID},
		})
		p.redirectToErrorPage(w, r, errCodeServerError)
		return
	}

	// Bind the session to the application instance the login was for, read
	// now: one deleted since verify redirected has no session to mint.
	client, cErr := p.queries.GetForwardAuthClientByHost(ctx, pgtype.Text{String: hostOf(r), Valid: true})
	if cErr != nil || client.Disabled || client.ClientID != ac.ClientID || ac.SessionID == "" {
		p.redirectToErrorPage(w, r, errCodeServerError)
		return
	}
	tok, mErr := mintFASession(ctx, p.kv, faSession{
		AccountID: ac.AccountID, ClientID: ac.ClientID, SessionID: ac.SessionID,
		ClientCreatedAt: faClientInstance(client), Host: hostOf(r),
	}, p.cfg.ForwardAuth.SessionTTL)
	if mErr != nil {
		p.redirectToErrorPage(w, r, errCodeServerError)
		return
	}
	http.SetCookie(w, faCookie(schemeOf(r) == "https", tok))
	// Return only over https to this callback's own host, which the
	// redirect_uri check above ties to the client's registered host. The host
	// is compared whole, never by prefix: https://app.acme.io.evil.example/ and
	// https://app.acme.io@evil.example/ both start with https://app.acme.io.
	// Any other address (a state minted before verify rebuilt it, say) lands
	// on the host's root; the login itself has succeeded.
	target := st.OriginalURL
	if u, err := url.Parse(target); err != nil || u.Scheme != "https" || u.Host != hostOf(r) || u.User != nil {
		target = "https://" + hostOf(r) + "/"
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// faStateFromThisBrowser reports whether the callback request carries the
// login-binding cookie whose digest the state recorded, under the name verify
// gave it. The callback is always https (ForwardAuthCallbackURI) while verify
// named the cookie by the scheme the proxy reported, so the state says which.
func faStateFromThisBrowser(r *http.Request, st *faState) bool {
	if st.BrowserHash == "" {
		return false
	}
	c, err := r.Cookie(faBindingCookieName(st.BindingSecure))
	return err == nil && c.Value != "" &&
		subtle.ConstantTimeCompare([]byte(faBindingHash(c.Value)), []byte(st.BrowserHash)) == 1
}

// faClearCookie returns a forward-auth cookie set to expire immediately,
// removing the per-domain session cookie on the protected host.
func faClearCookie(secure bool) *http.Cookie {
	c := faCookie(secure, "")
	c.MaxAge = -1
	return c
}

// HandleForwardAuthSignOut is reached on the protected domain via the routed
// ForwardAuthPathPrefix. It removes the per-domain forward-auth session (KV +
// cookie), then 302s to the IdP-domain sso-logout endpoint to terminate the
// Prohibitorum SSO session. The rd host is the trusted X-Forwarded-Host; the
// sso-logout endpoint re-validates it against the registered FA hosts.
//
// When the app's own page navigated here (see faSignOutFromAppPage) and the
// app session was live, the redirect carries a single-use sign-out pass for
// the session's account, and sso-logout signs out without asking. Anything
// else (a link on another site, an image or frame on the app's page, an
// expired app session, a browser that does not send the headers, a pass that
// could not be stored) carries none, and sso-logout asks the user first.
func (p *Provider) HandleForwardAuthSignOut(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	secure := schemeOf(r) == "https"
	// The account comes from what Pop removed, never from an earlier Get: a
	// concurrent sign-out may take the session in between.
	var sess *faSession
	if c, err := r.Cookie(faCookieName(secure)); err == nil && c.Value != "" {
		raw, _ := p.kv.Pop(ctx, faSessionKey(c.Value)) // best-effort single-use removal
		sess = parseFASession(raw)
	}
	http.SetCookie(w, faClearCookie(secure))

	rd := schemeOf(r) + "://" + hostOf(r) + "/"
	q := url.Values{}
	q.Set("rd", rd)
	if sess != nil && faSignOutFromAppPage(r) {
		if tok, err := mintFASignOut(ctx, p.kv, sess.AccountID); err == nil {
			q.Set("token", tok)
		}
	}
	http.Redirect(w, r, p.cfg.OIDC.Issuer+"/api/prohibitorum/forward-auth/sso-logout?"+q.Encode(), http.StatusFound)
}

// faSignOutFromAppPage reports whether the browser says a page on the
// protected host itself navigated the whole window to sign_out: its sign-out
// link, button or form. An image, frame, fetch or prefetch from the same
// origin does not count, since content posted in the app could start those
// without a click.
func faSignOutFromAppPage(r *http.Request) bool {
	h := r.Header
	return h.Get("Sec-Fetch-Site") == "same-origin" &&
		h.Get("Sec-Fetch-Mode") == "navigate" &&
		h.Get("Sec-Fetch-Dest") == "document" &&
		h.Get("Sec-Purpose") == ""
}

// ValidatedForwardAuthReturnURL parses rd and returns it only when its host is a
// registered AND enabled forward-auth host — a fail-closed open-redirect guard
// mirroring the verify host check (which rejects both unregistered and disabled
// hosts). Returns ("", false) otherwise. The host is matched in its canonical
// form, as verify matches X-Forwarded-Host.
func ValidatedForwardAuthReturnURL(ctx context.Context, q db.Querier, rd string) (string, bool) {
	if rd == "" {
		return "", false
	}
	u, err := url.Parse(rd)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", false
	}
	host, ok := forwardAuthRequestHost(u.Host)
	if !ok {
		return "", false
	}
	client, err := q.GetForwardAuthClientByHost(ctx, pgtype.Text{String: host, Valid: true})
	if err != nil || client.Disabled {
		return "", false
	}
	return rd, true
}

// schemeOf returns the request scheme, preferring the X-Forwarded-Proto header
// (set by Traefik) over TLS detection, falling back to "http".
func schemeOf(r *http.Request) string {
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		return p
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// hostOf returns the request's canonical host, preferring the X-Forwarded-Host
// header (set by Traefik) over r.Host; "" when it is not a DNS name, which no
// registered callback address or return address matches.
func hostOf(r *http.Request) string {
	raw := r.Header.Get("X-Forwarded-Host")
	if raw == "" {
		raw = r.Host
	}
	host, _ := forwardAuthRequestHost(raw)
	return host
}

// accountEmail returns the account's primary address, "" when none. The
// Remote-Email header is still written either way (an empty value), matching
// the pre-PHB-148 behavior of an account with no email.
func (p *Provider) accountEmail(ctx context.Context, accountID int32) string {
	addr, err := p.queries.GetAccountPrimaryEmail(ctx, accountID)
	if err != nil {
		return ""
	}
	return addr
}

// verifyForwardAuthPAT authenticates a forward-auth request by Personal Access
// Token. A selected_apps token reaches only its listed applications; every
// other level reaches whatever the owner can. Terminal: always writes a
// response. 401 = unresolvable/disabled owner; 403 = token not granted this app
// (or RBAC).
func (p *Provider) verifyForwardAuthPAT(w http.ResponseWriter, r *http.Request, raw string, client db.GetForwardAuthClientByHostRow) {
	ctx := r.Context()
	row, acct, failure, err := pat.Resolve(ctx, p.queries, raw)
	if err != nil {
		// A database failure says nothing about the token; do not report it as
		// invalid, which would prompt a client to discard a good credential.
		http.Error(w, "token lookup unavailable", http.StatusServiceUnavailable)
		return
	}
	if failure != "" {
		rec := audit.Record{
			Factor: audit.FactorPAT,
			Event:  audit.EventFail,
			Detail: map[string]any{"reason": string(failure), "client_id": client.ClientID},
		}
		if failure != pat.FailUnknown {
			rec.AccountID = &row.AccountID
		}
		audit.RecordOrLog(ctx, p.audit, rec)
		writeBearerError(w, r, http.StatusUnauthorized, "invalid token")
		return
	}
	if p.maintenanceDenies(ctx, acct) {
		acctID := acct.ID
		audit.RecordOrLog(ctx, p.audit, audit.Record{
			AccountID: &acctID,
			Factor:    audit.FactorPAT,
			Event:     audit.EventFail,
			Detail:    map[string]any{"reason": "maintenance", "client_id": client.ClientID},
		})
		http.Error(w, "service under maintenance", http.StatusServiceUnavailable)
		return
	}
	granted, gerr := p.patGrantsClient(ctx, row, client.ClientID)
	if gerr != nil {
		// A database failure says nothing about the grant; refuse without auditing a denial.
		http.Error(w, "token lookup unavailable", http.StatusServiceUnavailable)
		return
	}
	if !granted {
		acctID := acct.ID
		audit.RecordOrLog(ctx, p.audit, audit.Record{
			AccountID: &acctID,
			Factor:    audit.FactorPAT,
			Event:     audit.EventFail,
			Detail:    map[string]any{"reason": "pat_app_not_granted", "client_id": client.ClientID},
		})
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	decision, accessErr := p.evaluateOIDCAccess(ctx, acct.ID, client.ClientID)
	if accessErr != nil || !decision.Allowed {
		reason := "access_evaluation_failed"
		if accessErr == nil {
			reason = appAccessAuditReason(decision.Source)
		}
		acctID := acct.ID
		audit.RecordOrLog(ctx, p.audit, audit.Record{
			AccountID: &acctID,
			Factor:    audit.FactorOIDCClient,
			Event:     audit.EventAccessDenied,
			Detail: map[string]any{
				"reason":         reason,
				"client_id":      client.ClientID,
				"principal_kind": "pat",
			},
		})
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	remoteUser, principalErr := resolvePrincipal(ctx, p.queries, acct, forwardAuthPrincipalSource(client.PrincipalSource))
	if principalErr != nil {
		acctID := acct.ID
		audit.RecordOrLog(ctx, p.audit, audit.Record{
			AccountID: &acctID, Factor: audit.FactorOIDCClient, Event: audit.EventAccessDenied,
			Detail: map[string]any{"reason": "principal_unavailable", "client_id": client.ClientID, "principal_kind": "pat", "principal_source": forwardAuthPrincipalSource(client.PrincipalSource)},
		})
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	writeIdentityHeaders(w, remoteUser, acct.DisplayName, p.accountEmail(ctx, acct.ID), decision.ExposedGroupSlugs())
	_ = p.queries.TouchPATLastUsed(ctx, row.ID)
	w.WriteHeader(http.StatusOK)
}
