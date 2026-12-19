// Package server — handle_invite_federation.go
//
// Public HTTP entrypoint for the invite_only federation flow (stage 2
// of the invite_only chunk).
//
//	POST /api/prohibitorum/enrollments/{token}/start-federation
//	     {"provider": "<slug>", "returnTo": "…"}
//	    → {"redirect": "<the upstream OP's /authorize URL>"}, with the invite
//	      token stashed in FlowState so the resolver can apply the invite
//	      policy atomically.
//
// Parallel to /enrollments/{token}/register/begin (WebAuthn enrollment
// ceremony); the route is public — the bearer of the URL is the principal.
// Like the identity-link begin it is a same-origin JSON POST whose answer the
// enrollment page loads, so the global cross-origin protection refuses one
// started from another site: a link alone cannot make someone else's browser
// verify its upstream identity for the invitation (PHB-207). A verified
// identity is in any case claimable only from the browser that verified it
// (see inviteSnapshotFor).
//
// All "invite isn't redeemable" branches collapse onto authn.ErrInviteRequired
// inside federation.Service.BeginInvite — the handler is a thin shim.
// Audit-burn from a brute-force enumerator is bounded by the audit writer's
// own backoff (per the M5 audit fix, no IP-based rate limit lives here).
package server

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/contract"
	sessstore "prohibitorum/pkg/session"
)

type startFederationBody struct {
	Provider string `json:"provider,omitempty"`
	ReturnTo string `json:"returnTo,omitempty"`
}

// handleEnrollmentStartFederationHTTP serves
// POST /api/prohibitorum/enrollments/{token}/start-federation.
func (s *Server) handleEnrollmentStartFederationHTTP(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	if token == "" {
		// Collapse onto the same opaque code Service.BeginInvite uses for
		// every other "no good" branch — don't reveal that empty token is
		// rejected at a different layer than unknown token.
		writeAuthErr(w, authn.ErrInviteRequired())
		return
	}

	var body startFederationBody
	if r.ContentLength != 0 {
		if err := decodeStrictOperatorJSON(r, &body); err != nil {
			writeAuthErr(w, authn.ErrBadRequest())
			return
		}
	}
	returnTo, err := s.validateFederationReturnTo(body.ReturnTo)
	if err != nil {
		writeAuthErr(w, err)
		return
	}

	req, err := s.federationService.BeginInvite(r.Context(), token, body.Provider, returnTo)
	if err != nil {
		writeAuthErr(w, err)
		return
	}

	destination, err := federationBeginDestination(req)
	if err != nil {
		writeAuthErr(w, err)
		return
	}

	// Invite redemption shares the federation /callback, so bind the flow to
	// this browser with the same anti-forgery cookie the login flow uses (N4).
	http.SetCookie(w, sessstore.FedStateCookie(s.config, r, req.BrowserToken))
	writeJSON(w, contract.LoginResult{Redirect: destination})
}
