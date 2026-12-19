// Package server — handle_pairing.go
//
// HTTP handlers for the device-pairing-by-short-code flow. See
// pkg/auth/pairing.go for the state machine and security argument.
//
// Pairing is session issuance only — it does NOT register a passkey. After
// the new device receives a session via /pair/complete, it runs the
// existing /me/credentials/register/{begin,complete} flow to register a
// local passkey for next time. Doing WebAuthn at pair time would lock a
// throwaway user handle into the authenticator and break future
// discoverable login on the new device.
//
// The new device is identified by the pairing cookie that begin sets on it
// (sessstore.PairingCookie): status and complete read the pairing from that
// cookie and nothing else, so neither the code the approver types nor any
// value in logs, audit rows, KV or URLs redeems an approval.
//
// Endpoints:
//
//	POST /auth/devices/pair/begin    — anonymous. New device starts pairing
//	                                    and receives the pairing cookie.
//	GET  /auth/devices/pair/status   — pairing cookie. New device polls.
//	POST /auth/devices/pair/complete — pairing cookie. New device redeems an
//	                                    approved pairing for a session and a
//	                                    validated redirect from ?return_to=.
//	GET  /me/devices/pair/lookup     — authed. Show pairing context before
//	                                    confirmation.
//	POST /me/devices/pair/approve    — authed. Bind pairing to caller.
//	POST /me/devices/pair/cancel     — authed. Drop a pending pairing.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/sirupsen/logrus"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/contract"
	"prohibitorum/pkg/credential/pairing"
	"prohibitorum/pkg/logx"
	sessstore "prohibitorum/pkg/session"
)

// ----- POST /auth/devices/pair/begin (anonymous) ---------------------------

type pairBeginResp struct {
	Code        string    `json:"code"`        // raw 8-char
	DisplayCode string    `json:"displayCode"` // "XXXX-XXXX"
	ExpiresAt   time.Time `json:"expiresAt"`
}

func (s *Server) handlePairBeginHTTP(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP.IP(r)
	ua := r.UserAgent()
	p, secret, err := s.pairingStore.New(r.Context(), ua, ip)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	http.SetCookie(w, sessstore.PairingCookie(s.config, secret, time.Until(p.ExpiresAt)))
	logx.WithContext(r.Context()).WithFields(logrus.Fields{
		"event":       "auth.pairing_begin",
		"pairing_ref": p.Ref(),
		"client_ip":   ip,
	}).Info("auth")
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		Factor: audit.FactorSession,
		Event:  audit.EventUse,
		Detail: map[string]any{"reason": "pairing_begin", "pairing_ref": p.Ref()},
	})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(pairBeginResp{
		Code:        p.Code,
		DisplayCode: pairing.FormatPairingCode(p.Code),
		ExpiresAt:   p.ExpiresAt,
	})
}

// pairingFromCookie returns the record ID of the pairing this browser
// started, or "" when it holds no pairing cookie.
func (s *Server) pairingFromCookie(r *http.Request) string {
	c, err := r.Cookie(sessstore.CookieNameFor(s.config, sessstore.PairingCookieName))
	if err != nil || c.Value == "" {
		return ""
	}
	return pairing.IDForSecret(c.Value)
}

// ----- GET /auth/devices/pair/status (pairing cookie, polled) --------------

type pairStatusResp struct {
	Status    string    `json:"status"` // pending | approved | expired (consumed maps to expired)
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
}

func (s *Server) handlePairStatusHTTP(w http.ResponseWriter, r *http.Request) {
	id := s.pairingFromCookie(r)
	if id == "" {
		writeJSON(w, pairStatusResp{Status: "expired"})
		return
	}
	p, err := s.pairingStore.GetByID(r.Context(), id)
	if err != nil {
		// Not-found or expired both surface as "expired" — the PC's UI
		// reacts the same way (offer retry) and we don't leak whether the
		// id was ever valid.
		if ae := authn.AsAuthError(err); ae != nil && ae.Code == "pairing_not_found" {
			writeJSON(w, pairStatusResp{Status: "expired"})
			return
		}
		writeAuthErr(w, err)
		return
	}
	// Map the internal consumed marker to the public terminal "expired"
	// state. "consumed" is a store-internal state (the tombstone left in
	// KV after /pair/complete) and is not part of the public status union
	// (pending|approved|expired) the PC polls for; surfacing it would
	// wedge the polling loop with no retry path. Expired is the existing
	// terminal state the PC already handles (offer regenerate).
	status := string(p.Status)
	if status == string(pairing.PairingConsumed) {
		status = "expired"
	}
	writeJSON(w, pairStatusResp{
		Status:    status,
		ExpiresAt: p.ExpiresAt,
	})
}

// ----- POST /auth/devices/pair/complete (pairing cookie) -------------------
//
// Redeems the approved pairing named by the browser's pairing cookie for a
// session cookie. Returns SessionView so the PC can route to the appropriate
// landing page. The PC then runs the existing /me/credentials/register flow
// to add a local passkey.

type pairCompleteReq struct {
	// Remember is the pairing page's "keep me signed in" choice; absent
	// decodes as false.
	Remember bool `json:"remember"`
}

type pairCompleteResp struct {
	Session  contract.SessionView      `json:"session"`
	Redirect string                    `json:"redirect"`
	Account  *contract.SignedInAccount `json:"account,omitempty"`
}

func (s *Server) handlePairCompleteHTTP(w http.ResponseWriter, r *http.Request) {
	var body pairCompleteReq
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthErr(w, authn.ErrPairingNotFound())
		return
	}
	pairingID := s.pairingFromCookie(r)
	if pairingID == "" {
		writeAuthErr(w, authn.ErrPairingNotFound())
		return
	}
	// Atomically consume the pairing BEFORE loading the account or issuing
	// a session. Consume CAS-replaces the exact approved JSON with a
	// consumed marker (single-winner), so two concurrent /complete calls
	// produce exactly one CAS winner — only the winner holds the consumed
	// record and proceeds to session issuance. The loser sees the consumed
	// marker (a CAS mismatch) and receives pairing_state. A pending pairing
	// is NOT mutated — Consume returns pairing_not_approved and preserves the
	// ceremony for the user to approve. A malformed or absent record fails
	// closed without mutation.
	// A browser with no room for the approved account is refused on a peek,
	// so the pairing survives for when an account here has signed out.
	if peek, err := s.pairingStore.GetByID(r.Context(), pairingID); err == nil &&
		peek.Status == pairing.PairingApproved && !s.canSignIn(r, peek.ApprovedFor) {
		writeAuthErr(w, authn.ErrAccountLimitReached())
		return
	}
	p, err := s.pairingStore.Consume(r.Context(), pairingID)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	// p is the canonical approved record from the winning CAS. Trust it —
	// not a stale pre-consume object — for the account lookup and session.
	acct, err := s.accountLookupQ().GetAccountByID(r.Context(), p.ApprovedFor)
	if err != nil {
		// The pairing is already consumed; do NOT resurrect it. The user
		// must restart the flow. This is conservative and correct: the
		// account was approved at consume time, and a vanishing account
		// between consume and lookup is an exceptional state we surface
		// as account_not_found without re-arming the pairing.
		writeAuthErr(w, authn.ErrAccountNotFound())
		return
	}
	if acct.Disabled {
		writeAuthErr(w, authn.ErrAccountDisabled())
		return
	}
	if me := s.maintenanceLockout(r.Context(), acct.ID); me != nil {
		writeAuthErr(w, me)
		return
	}
	ip := s.clientIP.IP(r)
	returnTo := r.URL.Query().Get("return_to")
	// The session claims exactly how the approving session authenticated:
	// pairing proves only that session's consent, so it neither adds a method
	// (amr) nor drops the upstream IdP of a federated approver (PHB-224).
	// Approve always records a non-empty amr; an approved record without one
	// is not redeemable.
	if len(p.ApprovedAMR) == 0 {
		writeAuthErr(w, authn.ErrPairingState())
		return
	}
	if _, err := s.issueBrowserSession(w, r, sessstore.AttachParams{
		AccountID:     acct.ID,
		AMR:           p.ApprovedAMR,
		UpstreamIDPID: p.ApprovedUpstreamIDPID,
		Remember:      body.Remember,
	}, returnTo); err != nil {
		// Session issuance failed after the pairing was consumed. Do NOT
		// resurrect the consumed state — that would reopen the race. The
		// user restarts the pairing flow.
		writeAuthErr(w, err)
		return
	}

	http.SetCookie(w, sessstore.ClearedPairingCookie(s.config))
	logx.WithContext(r.Context()).WithFields(logrus.Fields{
		"event":       "auth.pairing_completed",
		"account_id":  acct.ID,
		"pairing_ref": p.Ref(),
		"client_ip":   ip,
	}).Info("auth")
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: &acct.ID,
		Factor:    audit.FactorSession,
		Event:     audit.EventSessionStart,
		Detail:    map[string]any{"via": "pairing", "pairing_ref": p.Ref()},
	})

	result := s.loginResult(r, acct.ID, returnTo)
	writeJSON(w, pairCompleteResp{
		Session:  s.sessionView(&acct),
		Redirect: result.Redirect,
		Account:  result.Account,
	})
}

// ----- GET /me/devices/pair/lookup (authed) --------------------------------
//
// User types the code on /me; the lookup returns the pairing's initiator
// context (UA + IP + age + the formatted code itself) so the user can
// verify it matches what's on the other device before approving.

type pairLookupResp struct {
	DisplayCode  string    `json:"displayCode"` // echo so /me UI can compare
	InitiatorUA  string    `json:"initiatorUa"`
	InitiatorIP  string    `json:"initiatorIp"`
	CreatedAt    time.Time `json:"createdAt"`
	ExpiresAt    time.Time `json:"expiresAt"`
	AlreadyBound bool      `json:"alreadyBound"`
}

func (s *Server) handlePairLookupHTTP(w http.ResponseWriter, r *http.Request) {
	sess := authn.SessionFromContext(r.Context())
	if sess == nil {
		writeAuthErr(w, authn.ErrNoSession())
		return
	}
	// Per-account cap on lookups — caps the brute-force surface against the
	// code space even though entropy already makes it impractical.
	if s.rateLimit(w, r, "pair_lookup:acct:"+strconv.Itoa(int(sess.Account.ID)), 20, time.Minute) {
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		writeAuthErr(w, authn.ErrPairingNotFound())
		return
	}
	p, err := s.pairingStore.LookupByCode(r.Context(), code)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	// If already approved for a different account, refuse to surface the
	// pairing — the code is no longer claimable by this caller.
	if p.Status == pairing.PairingApproved && p.ApprovedFor != sess.Account.ID {
		writeAuthErr(w, authn.ErrPairingNotFound())
		return
	}
	writeJSON(w, pairLookupResp{
		DisplayCode:  pairing.FormatPairingCode(p.Code),
		InitiatorUA:  p.InitiatorUA,
		InitiatorIP:  p.InitiatorIP,
		CreatedAt:    p.CreatedAt,
		ExpiresAt:    p.ExpiresAt,
		AlreadyBound: p.Status == pairing.PairingApproved && p.ApprovedFor == sess.Account.ID,
	})
}

// ----- POST /me/devices/pair/approve (authed) ------------------------------

type pairApproveReq struct {
	Code string `json:"code"`
}

func (s *Server) handlePairApproveHTTP(w http.ResponseWriter, r *http.Request) {
	sess := authn.SessionFromContext(r.Context())
	if sess == nil {
		writeAuthErr(w, authn.ErrNoSession())
		return
	}
	// Per-account approve cap, tighter than lookup. A legit user approves
	// new devices rarely; high rates indicate a script or a hijacked session.
	if s.rateLimit(w, r, "pair_approve:acct:"+strconv.Itoa(int(sess.Account.ID)), 10, time.Minute) {
		return
	}
	// Approving a pairing signs a new device in as this account, so it is
	// gated by fresh sudo: a recent sign-in or step-up, by passkey or by
	// password and TOTP. A stolen session cookie alone past that window
	// can't approve. The new session inherits this session's amr and
	// upstream IdP, so it never claims more than the approver proved.
	if s.requireFreshSudo(r.Context(), w, sess) {
		return
	}
	var body pairApproveReq
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthErr(w, authn.ErrPairingNotFound())
		return
	}
	p, err := s.pairingStore.LookupByCode(r.Context(), body.Code)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	approval, err := s.pairingApproval(r.Context(), sess)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	if err := s.pairingStore.Approve(r.Context(), p, approval); err != nil {
		writeAuthErr(w, err)
		return
	}
	logx.WithContext(r.Context()).WithFields(logrus.Fields{
		"event":       "auth.pairing_approved",
		"pairing_ref": p.Ref(),
		"account_id":  sess.Account.ID,
		"client_ip":   s.clientIP.IP(r),
	}).Info("auth")
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: &sess.Account.ID,
		Factor:    audit.FactorSession,
		Event:     audit.EventUse,
		Detail:    map[string]any{"reason": "pairing_approved", "pairing_ref": p.Ref()},
	})
	w.WriteHeader(http.StatusNoContent)
}

// ----- POST /me/devices/pair/cancel (authed) -------------------------------

func (s *Server) handlePairCancelHTTP(w http.ResponseWriter, r *http.Request) {
	sess := authn.SessionFromContext(r.Context())
	if sess == nil {
		writeAuthErr(w, authn.ErrNoSession())
		return
	}
	var body pairApproveReq
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthErr(w, authn.ErrPairingNotFound())
		return
	}
	p, err := s.pairingStore.LookupByCode(r.Context(), body.Code)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	// Refuse to cancel a pairing approved by a different account.
	if p.Status == pairing.PairingApproved && p.ApprovedFor != sess.Account.ID {
		writeAuthErr(w, authn.ErrPairingNotFound())
		return
	}
	if err := s.pairingStore.Cancel(r.Context(), p); err != nil {
		writeAuthErr(w, err)
		return
	}
	logx.WithContext(r.Context()).WithFields(logrus.Fields{
		"event":       "auth.pairing_cancelled",
		"pairing_ref": p.Ref(),
		"account_id":  sess.Account.ID,
	}).Info("auth")
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: &sess.Account.ID,
		Factor:    audit.FactorSession,
		Event:     audit.EventRevoke,
		Detail:    map[string]any{"reason": "pairing_cancelled", "pairing_ref": p.Ref()},
	})
	w.WriteHeader(http.StatusNoContent)
}

// pairingApproval reads how the approving session authenticated from its
// persisted row: the session the new device redeems inherits it.
func (s *Server) pairingApproval(ctx context.Context, sess *authn.Session) (pairing.Approval, error) {
	if sess.Data == nil || sess.Data.SessionID == "" {
		return pairing.Approval{}, authn.ErrNoSession()
	}
	row, err := s.sessionRowQ().GetSession(ctx, sess.Data.SessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return pairing.Approval{}, authn.ErrNoSession()
		}
		return pairing.Approval{}, err
	}
	if len(row.Amr) == 0 {
		return pairing.Approval{}, authn.ErrNoSession()
	}
	return pairing.Approval{
		AccountID:     sess.Account.ID,
		AMR:           row.Amr,
		UpstreamIDPID: row.UpstreamIdpID,
	}, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
