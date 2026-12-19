// Package server — handle_federation_confirm.go
//
// The /welcome federated-identity confirmation step. When the callback resolves
// a first-time (unconfirmed) federated identity it WITHHOLDS the durable session
// and instead mints a single-use, browser-bound confirmation grant (handled in
// handle_federation.go). These three public endpoints drive the /welcome page:
//
//	GET  /api/prohibitorum/auth/federation/-/confirm          → pending identity + avatar status
//	POST /api/prohibitorum/auth/federation/-/confirm          → YES: confirm + issue session
//	POST /api/prohibitorum/auth/federation/-/confirm/decline  → NO: invalidate the grant
//
// The grant lives in KV (ConfirmKey); the fed-state cookie carries
// "<grant-token>.<anti-forgery>". The GET peeks (non-consuming) so the page can
// render; the POST pops (single-use) so a confirmation cannot be replayed. Every
// invalid-grant branch collapses onto federation_state_invalid.
package server

import (
	"context"
	"net/http"
	"strings"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/avatar"
	"prohibitorum/pkg/contract"
	"prohibitorum/pkg/db"
	sessstore "prohibitorum/pkg/session"
)

// confirmFedQueries is the narrow query surface the /welcome confirm endpoints
// need: the GET reads the pending account + IdP display name; the POST stamps
// confirmed_at. Declared so tests can stub it (via Server.confirmFedOverride)
// without standing up *db.Queries; production leaves the override nil and
// confirmFedQ falls back to s.queries.
type confirmFedQueries interface {
	GetAccountByID(ctx context.Context, id int32) (db.Account, error)
	GetUpstreamIDPBySlug(ctx context.Context, slug string) (db.UpstreamIdp, error)
	ConfirmAccountIdentity(ctx context.Context, id int64) error
	// GetAccountPrimaryEmail feeds the confirm page's email line (PHB-148).
	GetAccountPrimaryEmail(ctx context.Context, id int32) (string, error)
}

func (s *Server) confirmFedQ() confirmFedQueries {
	if s.confirmFedOverride != nil {
		return s.confirmFedOverride
	}
	return s.queries
}

// handleFederationConfirmGet serves
// GET /api/prohibitorum/auth/federation/-/confirm — grant-scoped (fed-state
// cookie), no session. Reads the pending identity for the /welcome page.
func (s *Server) handleFederationConfirmGet(w http.ResponseWriter, r *http.Request) {
	token, anti := splitConfirmCookie(cookieValue(r, sessstore.CookieNameFor(s.config, sessstore.FedStateCookieName)))
	grant, err := s.federationService.PeekConfirmGrant(r.Context(), token, anti)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	acct, err := s.confirmFedQ().GetAccountByID(r.Context(), grant.AccountID)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	idp, err := s.confirmFedQ().GetUpstreamIDPBySlug(r.Context(), grant.ProviderSlug)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	view := contract.FederationConfirmView{
		IDPDisplayName: idp.DisplayName,
		DisplayName:    acct.DisplayName,
		Username:       acct.Username,
		Email:          s.primaryEmail(r.Context(), acct.ID),
		Application:    s.loginApplicationView(r.Context(), grant.App),
		ReturnTo:       grant.ReturnTo,
	}
	if len(s.config.PublicOrigins) > 0 {
		if u := avatar.AccountURL(acct, s.config.PublicOrigins[0]); u != "" {
			view.AvatarURL = &u
		}
	}
	writeJSON(w, view)
}

// handleFederationConfirmPost serves
// POST /api/prohibitorum/auth/federation/-/confirm — YES: single-use-consume the
// grant, stamp confirmed_at, and issue the durable session. A second POST with
// the same (now-popped) grant fails closed (federation_state_invalid).
func (s *Server) handleFederationConfirmPost(w http.ResponseWriter, r *http.Request) {
	token, anti := splitConfirmCookie(cookieValue(r, sessstore.CookieNameFor(s.config, sessstore.FedStateCookieName)))
	// Checked on a peek so a full browser keeps the grant: once an account
	// is signed out here, the same confirmation can go through.
	pending, err := s.federationService.PeekConfirmGrant(r.Context(), token, anti)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	if !s.canSignIn(r, pending.AccountID) {
		writeAuthErr(w, authn.ErrAccountLimitReached())
		return
	}
	grant, err := s.federationService.PopConfirmGrant(r.Context(), token, anti)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	// ConfirmAccountIdentity is idempotent (WHERE confirmed_at IS NULL): if the
	// identity was already confirmed by a concurrent request, this is a no-op and
	// the missing rows-affected check is intentional — the session is bound to
	// the grant's validated AccountID regardless.
	if err := s.confirmFedQ().ConfirmAccountIdentity(r.Context(), grant.IdentityID); err != nil {
		writeAuthErr(w, err)
		return
	}
	http.SetCookie(w, sessstore.ClearedFedStateCookie(s.config, r))

	// Carry the upstream AMR through the grant so a first-login user who
	// completed MFA at the upstream IdP keeps the "mfa" amr claim in their
	// session. Backfill with the generic RFC 8176 "federated" value only when the
	// upstream did not assert any methods (common for OPs that omit the amr claim).
	amr := grant.AMR
	if len(amr) == 0 {
		amr = []string{"federated"}
	}
	if me := s.maintenanceLockout(r.Context(), grant.AccountID); me != nil {
		writeAuthErr(w, me)
		return
	}
	// H1-sch: stamp the upstream IdP onto the session row (federated discriminator).
	idpID := grant.ProviderID
	if _, err := s.issueBrowserSession(w, r, sessstore.AttachParams{
		AccountID: grant.AccountID, AMR: amr, UpstreamIDPID: &idpID, Remember: grant.Remember,
	}, grant.ReturnTo); err != nil {
		writeAuthErr(w, err)
		return
	}
	accountID := grant.AccountID
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: &accountID,
		Factor:    audit.FactorFederationOIDC,
		Event:     audit.EventUse,
		Detail:    map[string]any{"reason": "confirm", "idp_id": grant.ProviderID},
	})
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: &accountID,
		Factor:    audit.FactorSession,
		Event:     audit.EventSessionStart,
		Detail:    map[string]any{"via": "federation"},
	})
	writeJSON(w, map[string]any{
		"redirect":         s.withAccountRef(r, grant.ReturnTo, grant.AccountID),
		"offerLocalSignin": grant.OfferLocalSignin,
		"account":          s.signedInAccount(r, grant.AccountID),
	})
}

// handleFederationConfirmDecline serves
// POST /api/prohibitorum/auth/federation/-/confirm/decline — NO: invalidate the
// grant (best-effort single-use consume) and clear the cookie. No session.
func (s *Server) handleFederationConfirmDecline(w http.ResponseWriter, r *http.Request) {
	token, anti := splitConfirmCookie(cookieValue(r, sessstore.CookieNameFor(s.config, sessstore.FedStateCookieName)))
	grant, _ := s.federationService.PopConfirmGrant(r.Context(), token, anti) // best-effort consume
	http.SetCookie(w, sessstore.ClearedFedStateCookie(s.config, r))
	// Emit the decline audit even on an invalid/missing grant (best-effort).
	var accountID *int32
	if grant != nil {
		id := grant.AccountID
		accountID = &id
	}
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: accountID,
		Factor:    audit.FactorFederationOIDC,
		Event:     audit.EventFail,
		Detail:    map[string]any{"reason": "confirm_declined"},
	})
	w.WriteHeader(http.StatusNoContent)
}

// cookieValue returns the named cookie's value, or "" when absent.
func cookieValue(r *http.Request, name string) string {
	if c, err := r.Cookie(name); err == nil {
		return c.Value
	}
	return ""
}

// splitConfirmCookie splits the "<grant-token>.<anti-forgery>" fed-state cookie
// value the confirm flow sets. A value with no '.' yields the whole string as
// the token and an empty anti-forgery (which fails the browser-binding check).
func splitConfirmCookie(v string) (token, antiForgery string) {
	if i := strings.IndexByte(v, '.'); i >= 0 {
		return v[:i], v[i+1:]
	}
	return v, ""
}

// primaryEmail returns the account's primary address, "" when none; the
// welcome page shows it so the user knows what applications will receive.
func (s *Server) primaryEmail(ctx context.Context, accountID int32) string {
	addr, err := s.confirmFedQ().GetAccountPrimaryEmail(ctx, accountID)
	if err != nil {
		return ""
	}
	return addr
}
