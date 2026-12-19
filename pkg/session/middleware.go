package session

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/credential/pat"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/weberr"
)

// Cookie names — referenced by handlers + tests.
const (
	SessionCookieName  = "prohibitorum_session"
	CeremonyCookieName = "prohibitorum_ceremony"
	// ConditionalCeremonyCookieName carries the login ceremony started for
	// username-field autofill (mediation=conditional), so that ceremony and a
	// button-started one can be pending at the same time.
	ConditionalCeremonyCookieName = "prohibitorum_ceremony_conditional"
	// FedStateCookieName carries the upstream-federation anti-forgery token
	// (audit follow-up N4). See FedStateCookie for the SameSite rationale.
	FedStateCookieName = "prohibitorum_fed_state"
	// PairingCookieName carries the browser secret of a device pairing the
	// browser started (see PairingCookie).
	PairingCookieName = "prohibitorum_pairing"
	// BrowserCookieName carries a random value that identifies this browser
	// to the sign-in throttle (see BrowserCookie).
	BrowserCookieName = "prohibitorum_browser"
	// InviteIdentityCookieName carries the browser token of a federation
	// flow that verified an identity for an invitation (see
	// InviteIdentityCookie).
	InviteIdentityCookieName = "prohibitorum_invite_identity"
)

// CookieNameFor returns the deployment-appropriate name for one of the base
// cookie names above: __Host-<base> in a secure deployment, base otherwise.
// Every cookie that binds authentication state to the browser goes through
// it, so a host that can write cookies for a sibling subdomain, or a network
// attacker on plain HTTP, cannot plant one the server would read. Cookies
// named this way are set with Secure, Path=/ and no Domain, as the prefix
// requires; set and read paths both call it so the names always match.
func CookieNameFor(cfg *configx.Config, base string) string {
	if secureCookies(cfg) {
		return "__Host-" + base
	}
	return base
}

// secureCookies reports whether session cookies should be hardened for a
// secure (HTTPS) deployment. Derived from the canonical public origin's scheme
// so the cookie identity is deployment-stable (not per-request) — required
// because the __Host- name must match between the set and read paths, and a
// TLS-terminating proxy must not flip it per request.
func secureCookies(cfg *configx.Config) bool {
	return cfg != nil && len(cfg.PublicOrigins) > 0 &&
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.PublicOrigins[0])), "https://")
}

// SessionCookieNameFor resolves the session cookie name for cfg. Exported so
// out-of-package readers (the logout handler, the OpenAPI security scheme) name
// the cookie identically to this package's set/clear/read paths.
func SessionCookieNameFor(cfg *configx.Config) string {
	return CookieNameFor(cfg, SessionCookieName)
}

// LoadSession returns a chi middleware that reads the browser's signed-in
// accounts from the two session cookies, selects the session this request
// acts as, and attaches it with authn.WithSession. The Browser itself is
// attached too (BrowserFromContext) for handlers that list, add or remove
// accounts.
//
// Selection: under /api/prohibitorum/ an X-Prohibitorum-Account header names
// the account by ID; a malformed value is 400 bad_request, and an account not
// signed in here leaves the request without a session, marked so
// authn.CheckContext answers account_not_signed_in. Everywhere else, and
// without the header, the default account is used: the first one signed in.
// The URL's `u` is never read here — the dashboard resolves it to an ID.
//
// Does NOT reject missing/invalid sessions — that's per-route via
// registerOp's Check. A disabled account's entry is revoked and dropped; when
// it is the selected account a sentinel session (no token, no data) is
// attached so Check answers account_disabled.
func LoadSession(cfg *configx.Config, q db.Querier, store *SessionStore, ipOf func(*http.Request) string) func(http.Handler) http.Handler {
	return NewManager(cfg, q, store, ipOf).LoadSession()
}

// LoadSession is the middleware form of the manager; see the package-level
// LoadSession.
func (m *Manager) LoadSession() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A management API or OIDC authorize request carrying a PAT is
			// answered for the token alone; the cookie is not consulted.
			if pat.SelectsManagementAuth(r) || pat.SelectsAuthorizeAuth(r) {
				next.ServeHTTP(w, r)
				return
			}
			b := m.newBrowser(r)
			ctx := WithBrowser(r.Context(), b)
			b.ctx = ctx

			var sess *authn.Session
			raw := r.Header.Get(AccountHeader)
			if raw != "" && strings.HasPrefix(r.URL.Path, "/api/prohibitorum/") {
				id, ok := parseAccountID(raw)
				if !ok {
					weberr.WriteJSON(w, "bad_request", nil, weberr.RequestIDFromContext(r.Context()))
					return
				}
				if sess = b.Select(id); sess == nil {
					ctx = authn.WithAccountNotSignedIn(ctx)
				}
			} else if len(b.entries) > 0 {
				sess = b.Default()
			}
			if sess != nil {
				if sess.Data != nil {
					w.Header().Set(AccountHeader, strconv.FormatInt(int64(sess.Account.ID), 10))
					// A request that names its account, or one from a browser
					// holding a single account, is that account's activity. A
					// header-less request on a multi-account browser (a page or
					// asset load, a protocol endpoint before it settles on an
					// account) is no particular account's, so it slides none.
					if raw != "" || len(b.entries) == 1 {
						b.Touch(sess.Account.ID)
					}
				}
				ctx = authn.WithSession(ctx, sess)
			}
			r = r.WithContext(ctx)
			b.r = r
			bw := &browserWriter{ResponseWriter: w, b: b}
			next.ServeHTTP(bw, r)
			if !bw.wrote {
				// Nothing written yet: the server will send an implicit 200,
				// so the cookies still fit in the header.
				b.Flush(w.Header())
			}
		})
	}
}

// browserWriter rewrites the session cookies, when an entry changed during
// the request, just before the response header goes out.
type browserWriter struct {
	http.ResponseWriter
	b     *Browser
	wrote bool
}

func (w *browserWriter) WriteHeader(code int) {
	if !w.wrote {
		w.wrote = true
		w.b.Flush(w.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *browserWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *browserWriter) Flush() {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *browserWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ----- cookie helpers -------------------------------------------------------

// ClearedSessionCookies expires both session cookies (sign out of every
// account). Name + Path + attributes match the set path or browsers would
// create a new empty cookie rather than clearing the existing one.
func ClearedSessionCookies(cfg *configx.Config) []*http.Cookie {
	return []*http.Cookie{
		browserCookie(cfg, true, "", 0),
		browserCookie(cfg, false, "", 0),
	}
}

// HandoffCookieName carries the key of a redirect the dashboard asked a
// protocol hop to hold for the browser (server navigationMW). Each held
// redirect has its own cookie, named HandoffCookieName_<flow>, so two hops
// answered at once do not overwrite each other's key.
const HandoffCookieName = "prohibitorum_handoff"

// HandoffCookie is HttpOnly so the page that asked for the hop never learns
// the key. flow is the held redirect's public name, cookie-name safe. Path is
// / as the __Host- name requires (CookieNameFor); Max-Age 60 mirrors the KV
// TTL and the handoff address clears it when it spends it.
func HandoffCookie(cfg *configx.Config, flow, value string) *http.Cookie {
	return &http.Cookie{
		Name:     CookieNameFor(cfg, HandoffCookieName+"_"+flow),
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   secureCookies(cfg),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   60,
	}
}

// ClearedHandoffCookie expires the handoff cookie of flow.
func ClearedHandoffCookie(cfg *configx.Config, flow string) *http.Cookie {
	c := HandoffCookie(cfg, flow, "")
	c.MaxAge = -1
	return c
}

// CeremonyCookie carries the random key that links /auth/login/begin and
// /auth/login/complete. name is CeremonyCookieName for a button-started (modal)
// ceremony and ConditionalCeremonyCookieName for an autofill (conditional) one;
// each mediation keeps its own cookie so neither begin overwrites the other's
// pending ceremony. name is a base name: the cookie is named by CookieNameFor,
// so Path is / as the __Host- prefix requires. SameSite=Strict because the
// ceremony is always same-origin and we want maximum tightness during the
// ~5 minute window. Max-Age 300 mirrors the KV TTL.
func CeremonyCookie(cfg *configx.Config, _ *http.Request, name, value string) *http.Cookie {
	return &http.Cookie{
		Name:     CookieNameFor(cfg, name),
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		// Secure derives from the deployment-stable public-origin scheme
		// (secureCookies), matching FreshSessionCookie/FedStateCookie — NOT a
		// per-request isSecure(r) probe, which returns false behind a
		// TLS-terminating proxy and would ship this cookie without Secure on an
		// https deployment (audit SESS-2).
		Secure:   secureCookies(cfg),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   300,
	}
}

// ClearedCeremonyCookie expires the named ceremony cookie. Path matches the
// issue path.
func ClearedCeremonyCookie(cfg *configx.Config, r *http.Request, name string) *http.Cookie {
	c := CeremonyCookie(cfg, r, name, "")
	c.MaxAge = -1
	return c
}

// FedStateCookie carries the anti-forgery token that binds an upstream-OIDC
// federation login (and invite) flow to the initiating browser (audit
// follow-up N4). It is set at /federation/{slug}/login (and
// /enrollments/{token}/start-federation) and required to match at the
// /callback.
//
// SameSite=Lax — NOT Strict — is deliberate and load-bearing: the OIDC callback
// is a cross-site, top-level GET navigation initiated by the upstream IdP, and
// SameSite=Strict suppresses cookies on cross-site-initiated navigations, which
// would break the legitimate callback. Lax IS sent on top-level GET navigations
// (exactly like the session cookie, which is Lax for the same reason). The
// local WebAuthn CeremonyCookie can afford Strict only because that ceremony is
// fully same-origin. The name comes from CookieNameFor and Path is /, so in a
// secure deployment the browser accepts the cookie only from this host
// (__Host-): a sibling subdomain cannot plant a state of its own and sign the
// browser in as another account (PHB-219). Secure is deployment-derived
// (secureCookies) so it is stable across the set/read requests. MaxAge tracks
// the federation state TTL.
func FedStateCookie(cfg *configx.Config, _ *http.Request, value string) *http.Cookie {
	maxAge := int(cfg.Federation.StateTTL.Seconds())
	if maxAge <= 0 {
		maxAge = 600
	}
	return &http.Cookie{
		Name:     CookieNameFor(cfg, FedStateCookieName),
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   secureCookies(cfg),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	}
}

// ClearedFedStateCookie expires the federation anti-forgery cookie. Attributes
// MUST match FedStateCookie or the browser creates a new empty cookie instead.
func ClearedFedStateCookie(cfg *configx.Config, r *http.Request) *http.Cookie {
	c := FedStateCookie(cfg, r, "")
	c.MaxAge = -1
	return c
}

// InviteIdentityCookie holds the browser token of the federation flow that
// verified an identity for an invitation; the invitation stores only its
// digest. Completing the enrollment from a browser without it ignores the
// verified identity, so the bearer of an invitation link cannot claim an
// identity someone else's browser verified (PHB-207). Strict, because every
// enrollment request that reads it is same-origin; it lives as long as the
// invitation it belongs to.
func InviteIdentityCookie(cfg *configx.Config, value string, maxAge time.Duration) *http.Cookie {
	return &http.Cookie{
		Name:     CookieNameFor(cfg, InviteIdentityCookieName),
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   secureCookies(cfg),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   max(int(maxAge.Seconds()), 1),
	}
}

// PairingCookie holds the browser secret of a device pairing this browser
// started. Only the initiating browser has it: the pairing's status and its
// redemption both require it, so neither the pairing code nor anything the
// server logs or stores can redeem the approval (PHB-203, PHB-240). Strict
// because every pairing request is same-origin; Max-Age follows the pairing.
func PairingCookie(cfg *configx.Config, value string, maxAge time.Duration) *http.Cookie {
	return &http.Cookie{
		Name:     CookieNameFor(cfg, PairingCookieName),
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   secureCookies(cfg),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(maxAge.Seconds()),
	}
}

// ClearedPairingCookie expires the pairing cookie.
func ClearedPairingCookie(cfg *configx.Config) *http.Cookie {
	c := PairingCookie(cfg, "", 0)
	c.MaxAge = -1
	return c
}

// BrowserCookie identifies the browser to the sign-in throttle. It is set when
// an account signs in, and the server remembers (by BrowserKey) which accounts
// signed in on it: those accounts' failed attempts from this browser are
// counted apart from everyone else's, so failures elsewhere cannot lock the
// owner out here (PHB-245). It authenticates nothing. Lax so it also arrives
// on the federation callback's top-level navigation.
func BrowserCookie(cfg *configx.Config, value string) *http.Cookie {
	return &http.Cookie{
		Name:     CookieNameFor(cfg, BrowserCookieName),
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   secureCookies(cfg),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(authn.TrustedBrowserMaxAge.Seconds()),
	}
}

// NewBrowserCookieValue returns a fresh browser cookie value: 32 random
// bytes, base64url.
func NewBrowserCookieValue() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// BrowserKey is the stored form of a browser cookie value: hex SHA-256. An
// empty or implausible value has no key.
func BrowserKey(value string) string {
	if len(value) < 32 || len(value) > 128 {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// BrowserKeyFromRequest returns the BrowserKey of the request's browser
// cookie, or "".
func BrowserKeyFromRequest(cfg *configx.Config, r *http.Request) string {
	c, err := r.Cookie(CookieNameFor(cfg, BrowserCookieName))
	if err != nil {
		return ""
	}
	return BrowserKey(c.Value)
}
