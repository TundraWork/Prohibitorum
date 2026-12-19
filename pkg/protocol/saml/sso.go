package saml

import (
	"context"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/beevik/etree"
	crewjam "github.com/crewjam/saml"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/db"
)

// samlSSORate caps SP-initiated SSO issuance per authenticated account and per
// SP. 60/min is generous for any legitimate browser SSO flow (each is a single
// redirect) while bounding a compromised session's ability to spray assertions
// at one or many SPs. Mirrors the OIDC authorizeRate* constants.
const (
	samlSSORateMax    = 60
	samlSSORateWindow = time.Minute
)

// SAML status-code URIs for non-success Responses. Pinned here to guard against
// namespace drift.
const (
	statusRequester = "urn:oasis:names:tc:SAML:2.0:status:Requester"
	statusResponder = "urn:oasis:names:tc:SAML:2.0:status:Responder"
	statusNoPassive = "urn:oasis:names:tc:SAML:2.0:status:NoPassive"
	// statusInvalidNameIDPolicy is the second-level status returned when an SP
	// requests a concrete NameIDPolicy/@Format this IdP cannot produce for it
	// (D8). Paired under statusRequester, matching Shibboleth/ADFS/Entra.
	statusInvalidNameIDPolicy = "urn:oasis:names:tc:SAML:2.0:status:InvalidNameIDPolicy"
	// statusRequestDenied is the second-level status for an authenticated user
	// who is NOT authorized for this SP (live per-app policy). Paired under
	// statusResponder — the failure is on the IdP side (a policy decision), not a
	// malformed request — and returned only on the passive (IsPassive) terminal
	// path; interactive denials go to the IdP's own /error page instead.
	statusRequestDenied = "urn:oasis:names:tc:SAML:2.0:status:RequestDenied"
)

// autoPostFormTmpl renders a self-submitting HTML form that POSTs a SAMLResponse
// (and optional RelayState) to the SP's ACS URL — the HTTP-POST binding's
// browser bounce. html/template auto-escapes every interpolation: the ACS URL
// is already DB-validated (resolveACS only ever returns a registered Location),
// and RelayState is attacker-influenced so MUST be HTML-escaped here. A
// <noscript> submit button keeps the flow usable without JavaScript.
var autoPostFormTmpl = template.Must(template.New("samlpost").Parse(`<!DOCTYPE html>
<html lang="en">
<head><meta charset="utf-8"><title>Continue sign-in</title></head>
<body onload="document.forms[0].submit()">
<noscript><p>JavaScript is disabled. Click the button to continue.</p></noscript>
<form method="post" action="{{.ACSURL}}">
<input type="hidden" name="SAMLResponse" value="{{.SAMLResponse}}">
{{if .HasRelayState}}<input type="hidden" name="RelayState" value="{{.RelayState}}">
{{end}}<noscript><input type="submit" value="Continue"></noscript>
</form>
</body>
</html>`))

// autoPostData is the template payload for autoPostFormTmpl.
type autoPostData struct {
	ACSURL        string
	SAMLResponse  string
	RelayState    string
	HasRelayState bool
}

// HandleSSO implements the SP-initiated Web Browser SSO profile at
// GET /saml/sso. It orchestrates the full flow described in the SAML design
// (§Data flow steps 2–9): parse + validate the inbound AuthnRequest, gate on a
// live IdP session (bouncing unauthenticated users to /login), rate-limit,
// enforce single-use replay, resolve the NameID + attributes, build + sign the
// Response, persist a saml_session row for SLO, audit, and auto-POST the
// Response to the SP's ACS.
//
// SECURITY — error-channel ordering: until the AuthnRequest is parsed and its
// SP + ACS are DB-validated, the request target is UNTRUSTED, so EVERY parse
// failure dead-ends at the IdP's OWN SPA /error page (via ssoParseError →
// errorPage) and is NEVER redirected to an SP-supplied URL (open-redirect /
// assertion-exfiltration guard, mirroring the OIDC authorize handler).
func (i *IdP) HandleSSO(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// A sign-in that interrupted an HTTP-POST request comes back as GET with
	// the key its form was kept under; replay it as the POST the SP sent.
	if replay, ok, perr := i.postContinueRequest(ctx, r); ok {
		if errors.Is(perr, ErrKeptRequestExpired) {
			i.errorPage(w, r, "saml_request_expired", "post_request_expired", perr)
			return
		}
		if perr != nil {
			i.ssoParseError(w, r, perr)
			return
		}
		r = replay
	}

	// Bound the POST body before any form parse (N7). GET carries the request
	// in the (already-DEFLATE-capped) query string.
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, maxSAMLPostBody)
	}

	// (2/3/4-parse) Parse + validate. Any error here is on the untrusted side
	// of the open-redirect guard → DIRECT error, never a redirect to an
	// SP-chosen target. Bad-request-class errors map to 400; an unexpected
	// (e.g. DB) error maps to 500.
	req, err := i.parseAuthnRequest(ctx, r)
	if err != nil {
		i.ssoParseError(w, r, err)
		return
	}
	sp := req.SP

	// (5a) Which account. With several accounts signed in and no valid
	// account choice for this SP, the reader picks one first; a passive
	// request cannot show the chooser and answers NoPassive. Before the
	// replay consume, so the request comes back from the chooser intact.
	sess, needChoice := i.chooseSession(r, authn.ChooserKindSAML, sp.EntityID)
	if needChoice {
		if req.IsPassive {
			i.answerPassive(w, r, req, statusNoPassive)
			return
		}
		resume, rerr := i.ssoResumePath(ctx, r)
		if rerr != nil {
			i.keepPostRequestFailed(w, r, rerr)
			return
		}
		if cerr := i.redirectToChooser(w, r, authn.ChooserKindSAML, sp.EntityID, resume); cerr != nil {
			i.errorPage(w, r, "server_error", "account_chooser", cerr)
		}
		return
	}

	// (5) Session gate. A nil session, the disabled-mid-session sentinel
	// (non-nil Session with Data == nil, attached by LoadSession when an
	// account is disabled), or an explicitly-disabled account all count as
	// "not authenticated". Widening this guard also keeps the sess.Data deref
	// below safe (the OIDC deep-audit lesson). Mirrors OIDC HandleAuthorize.
	if sess == nil || sess.Data == nil || (sess.Account != nil && sess.Account.Disabled) {
		if req.IsPassive {
			// The SP forbade an interactive login bounce. Because this IS a
			// terminal Response, the replay key is consumed here too.
			i.answerPassive(w, r, req, statusNoPassive)
			return
		}
		// Send the user to the login page; on success they return to this
		// SSO request and the flow re-runs and issues: the same URL for the
		// redirect binding, the kept form's key for the POST binding. This is
		// NOT an SP redirect, so use a plain redirect to our own login.
		returnTo, rerr := i.ssoReturnURL(ctx, r)
		if rerr != nil {
			i.keepPostRequestFailed(w, r, rerr)
			return
		}
		loginURL := i.baseURL() + "/login?return_to=" + url.QueryEscape(returnTo)
		http.Redirect(w, r, loginURL, http.StatusFound)
		return
	}

	// The maintenance gate in front of this handler only saw the browser's
	// accounts; the account this request acts as is known from here on.
	if i.maintenanceDenies(ctx, *sess.Account) {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}

	// (5b) Live per-app access gate. The user is authenticated and enabled; a
	// restricted SP requires a manual allow or matching rule group. NO admin
	// bypass. Placed right after the session gate (before rate-limit /
	// replay-consume / build) so an unauthorized user neither spends rate budget
	// nor consumes the single-use AuthnRequest ID. Evaluation errors fail closed.
	decision, accessErr := i.evaluateSAMLAccess(ctx, sess.Data.AccountID, sp.ID)
	if accessErr != nil {
		i.errorPage(w, r, "server_error", "access_evaluate", accessErr)
		return
	}
	if !decision.Allowed {
		acctID := sess.Data.AccountID
		audit.RecordOrLog(ctx, i.audit, audit.Record{
			AccountID: &acctID,
			Factor:    audit.FactorSAMLSP,
			Event:     audit.EventAccessDenied,
			IP:        audit.ParseIPOrNil(i.auditIP(r)),
			UserAgent: r.UserAgent(),
			Detail: map[string]any{
				"reason": samlAccessAuditReason(decision.Source),
				"sp":     sp.EntityID,
			},
		})
		if req.IsPassive {
			// The SP forbade an interactive bounce: a terminal
			// Responder/RequestDenied Response, spending the request ID.
			i.answerPassive(w, r, req, statusRequestDenied)
			return
		}
		// Interactive: send the user to the IdP's own /error page.
		// The page names the application from this request's address and
		// offers to run it again; a POST-binding request is kept to have one.
		// A request that cannot be kept gets the page without either.
		returnTo, _ := i.ssoResumePath(ctx, r)
		http.Redirect(w, r, i.accessDeniedURL(r, returnTo, sess.Data.AccountID), http.StatusFound)
		return
	}

	// (4-rate) Per-account + per-SP rate limit. The user is authenticated, so a
	// direct 429 is appropriate (no point bouncing an over-limit caller).
	acctKey := "saml:sso:acct:" + strconv.Itoa(int(sess.Data.AccountID))
	spKey := "saml:sso:sp:" + sp.EntityID
	for _, key := range []string{acctKey, spKey} {
		if !i.rl.Allow(key, samlSSORateMax, samlSSORateWindow) {
			if ra := i.rl.RetryAfter(key); ra > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(int(ra.Seconds())+1))
			}
			i.errorPage(w, r, "rate_limited", "rate_limited", nil)
			return
		}
	}

	// (6/7-prep) Recover the authentication-context snapshot for AuthnInstant.
	// Pulled AHEAD of consumeAuthnRequestID (a deliberate ordering change,
	// mirroring the OIDC authorize handler): authTime is needed to evaluate the
	// ForceAuthn re-auth gate below, and that gate may 302-bounce the request to
	// /login — which returns to this exact SSO URL and re-runs the handler. If we
	// consumed the single-use replay key before the bounce, the legitimate return
	// trip would trip replay. So consume only AFTER the gate is satisfied.
	row, err := i.queries.GetSession(ctx, sess.Data.SessionID)
	if err != nil {
		// Uniform body (mirrors the OIDC authorize handler) so the HTTP response
		// never leaks which backend step failed; the specific cause stays in err.
		i.errorPage(w, r, "server_error", "session_load", err)
		return
	}
	authTime := row.AuthTime.Time

	// Forced re-auth (SAML ForceAuthn, spec D5). IsPassive wins when both set
	// (OASIS Core): a ForceAuthn+IsPassive request cannot be satisfied
	// interactively → NoPassive. Otherwise a pre-existing session may not
	// satisfy ForceAuthn; bounce to login (single-use nonce in &reauth=). A stale
	// session (authTime predating the demand) never satisfies it — ConsumeReauth
	// compares authTime against the demand instant.
	if req.ForceAuthn {
		if req.IsPassive {
			// Cannot re-authenticate interactively in passive mode.
			i.answerPassive(w, r, req, statusNoPassive)
			return
		}
		reauthNonce := r.URL.Query().Get("reauth")
		satisfied := false
		if reauthNonce != "" {
			ok, cerr := authn.ConsumeReauth(ctx, i.kv, "saml:reauth:", reauthNonce, sess.Data.AccountID, authTime)
			if cerr != nil {
				i.errorPage(w, r, "server_error", "reauth_consume", cerr)
				return
			}
			satisfied = ok
		}
		if !satisfied {
			nonce, derr := authn.DemandReauth(ctx, i.kv, "saml:reauth:", sess.Data.AccountID)
			if derr != nil {
				i.errorPage(w, r, "server_error", "reauth_demand", derr)
				return
			}
			// Preserve the SP-signed raw query EXACTLY (the redirect-binding
			// signature covers the raw SAMLRequest/RelayState/SigAlg octets;
			// parseAuthnRequest reconstructs the signed octet string from
			// r.URL.RawQuery on the return trip, so re-encoding here — e.g.
			// normalizing %2f→%2F — would break verification). Only add/replace
			// the reauth nonce (base64url, URL-safe → needs no escaping); drop any
			// stale reauth so a re-bounce can't carry a spent one.
			rawQuery := r.URL.RawQuery
			if r.Method == http.MethodPost && r.URL.Query().Get(postContinueParam) == "" {
				// The POST binding's request is in the body: keep its form and
				// come back with the key instead.
				key, kerr := i.keepPostRequest(ctx, r)
				if kerr != nil {
					i.keepPostRequestFailed(w, r, kerr)
					return
				}
				rawQuery = postContinueParam + "=" + key
			}
			kept := append(rawQueryWithout(rawQuery, "reauth"), "reauth="+nonce)
			ret := i.baseURL() + r.URL.Path + "?" + strings.Join(kept, "&")
			// The reader re-authenticates the account this request settled
			// on, so the sign-in page starts with it.
			loginURL := i.baseURL() + "/login?return_to=" + url.QueryEscape(ret) + "&login_hint=" + url.QueryEscape(sess.Account.Username)
			http.Redirect(w, r, loginURL, http.StatusFound)
			return
		}
	}

	// (4-replay) Single-use replay enforcement on the terminal/issue path. A
	// replayed ID is a client error → 400; any other KV error → 500. Placed
	// BEFORE the advisory-consent gate (below): a replayed AuthnRequest during the
	// consent window is rejected, and because the consent resume issues from the
	// stashed (gate-time-validated) context — NOT by re-running HandleSSO — the
	// single-use ID is correctly spent exactly once. (Declining/expiry means the
	// SP must send a fresh AuthnRequest, which is acceptable.)
	if cerr := i.consumeRequest(ctx, r, sp.EntityID, req.RequestID); cerr != nil {
		if errors.Is(cerr, ErrReplayedRequest) {
			// Emit a saml_sp|fail audit record: the SP is known (resolved above),
			// so this is attributable. The session exists at this point (past the
			// session gate), so include the account ID.
			var replayAcctID *int32
			if sess != nil && sess.Data != nil {
				aid := sess.Data.AccountID
				replayAcctID = &aid
			}
			audit.RecordOrLog(ctx, i.audit, audit.Record{
				AccountID: replayAcctID,
				Factor:    audit.FactorSAMLSP,
				Event:     audit.EventFail,
				IP:        audit.ParseIPOrNil(i.auditIP(r)),
				UserAgent: r.UserAgent(),
				Detail: map[string]any{
					"reason": "replayed_request",
					"sp":     sp.EntityID,
				},
			})
			i.errorPage(w, r, "saml_replayed", "request_replayed", cerr)
		} else {
			i.errorPage(w, r, "server_error", "replay_consume", cerr)
		}
		return
	}

	// NameIDPolicy/@Format (D8): honor a requested concrete format only if we
	// can produce it; unspecified/absent → our configured format; otherwise
	// InvalidNameIDPolicy (Shibboleth/ADFS/Entra behavior). The escape hatch is
	// 'unspecified', which real SPs use to let the IdP pick. This is a terminal
	// answer to the SP; the AuthnRequest ID was already consumed above, so an
	// InvalidNameIDPolicy answer is single-use just like the NoPassive path.
	// Evaluated HERE — right after the replay consume and BEFORE the subjectID
	// DB read/write and projectAttributes — so a format mismatch short-circuits
	// without that wasted work (both req.NameIDFormat and sp.NameIDFormat are
	// known immediately after parse + SP load).
	const nameIDUnspecified = "urn:oasis:names:tc:SAML:2.0:nameid-format:unspecified"
	if f := req.NameIDFormat; f != "" && f != nameIDUnspecified && f != sp.NameIDFormat {
		respXML, berr := i.buildStatusResponse(ctx, req.ACSURL, req.RequestID, statusRequester, statusInvalidNameIDPolicy)
		if berr != nil {
			i.errorPage(w, r, "server_error", "build_status_response", berr)
			return
		}
		i.writeAutoPost(w, req.ACSURL, respXML, req.RelayState)
		return
	}

	// Consent gate. A passive request cannot show the consent screen, so it
	// gets an assertion only when the account already consented to this SP;
	// otherwise it is answered NoPassive (PHB-211), as an OIDC prompt=none
	// request without a grant gets consent_required. Placed AFTER the single-use replay consume (above) and right before issuance:
	// the gate stashes the already-validated issue context (ACS, InResponseTo,
	// RelayState) in the ticket, and the /saml/sso/resume endpoint emits the
	// assertion from that stash — so this works for every binding, including
	// POST-binding SP-initiated SSO whose request body the browser cannot replay.
	if req.IsPassive {
		has, herr := i.queries.HasSAMLConsent(r.Context(), db.HasSAMLConsentParams{AccountID: sess.Account.ID, SpID: sp.ID})
		if herr != nil {
			i.errorPage(w, r, "server_error", "consent_lookup", herr)
			return
		}
		if !has {
			// The request ID was consumed above, so this answer is
			// single-use without answerPassive's own consume.
			respXML, berr := i.buildStatusResponse(r.Context(), req.ACSURL, req.RequestID, statusResponder, statusNoPassive)
			if berr != nil {
				i.errorPage(w, r, "server_error", "build_status_response", berr)
				return
			}
			i.writeAutoPost(w, req.ACSURL, respXML, req.RelayState)
			return
		}
	} else {
		if redirected, cerr := i.maybeDemandSAMLConsent(w, r, *sess.Account, sp, req.ACSURL, req.RequestID, req.RelayState, req.ForceAuthn); cerr != nil {
			i.errorPage(w, r, "server_error", "consent_stash", cerr)
			return
		} else if redirected {
			return
		}
	}

	// (6–9) Issue the assertion (shared with IdP-initiated + consent-resume).
	i.issueAssertion(w, r, *sess.Account, sp, req.ACSURL, req.RequestID, req.RelayState, authTime, sess.Data.SessionID, "sso", decision.ExposedGroupSlugs())
}

// answerPassive answers a request with a terminal Responder/<subStatus>
// Response carrying no assertion. A terminal answer is the single use of the
// request ID, so it is consumed first.
func (i *IdP) answerPassive(w http.ResponseWriter, r *http.Request, req *authnReq, subStatus string) {
	if cerr := i.consumeRequest(r.Context(), r, req.SP.EntityID, req.RequestID); cerr != nil {
		if errors.Is(cerr, ErrReplayedRequest) {
			i.errorPage(w, r, "saml_replayed", "request_replayed", cerr)
		} else {
			i.errorPage(w, r, "server_error", "replay_consume", cerr)
		}
		return
	}
	respXML, berr := i.buildStatusResponse(r.Context(), req.ACSURL, req.RequestID, statusResponder, subStatus)
	if berr != nil {
		i.errorPage(w, r, "server_error", "build_status_response", berr)
		return
	}
	i.writeAutoPost(w, req.ACSURL, respXML, req.RelayState)
}

// ssoParseError maps a parseAuthnRequest error to a browser-navigated /error
// redirect. Every case is on the untrusted side of the open-redirect guard, so
// none routes back to an SP-supplied URL — they all dead-end at the SPA /error
// page. Client-class errors (decode/SP/signature/ACS/Destination/malformed/
// oversize) map to saml_request_invalid; anything else (e.g. a DB failure during
// SP lookup) maps to server_error.
func (i *IdP) ssoParseError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrUnknownSP),
		errors.Is(err, ErrInvalidACS),
		errors.Is(err, ErrBadDestination),
		errors.Is(err, ErrMalformedRequest),
		errors.Is(err, ErrOversizeRequest),
		errors.Is(err, ErrMissingSAMLRequest),
		errors.Is(err, ErrMissingSignature),
		errors.Is(err, ErrBadSignature),
		errors.Is(err, errNoSignature),
		errors.Is(err, errWeakSigAlg),
		errors.Is(err, errBadSigAlg),
		errors.Is(err, errSigRefMismatch),
		errors.Is(err, errXMLDTD),
		errors.Is(err, errDuplicateID),
		errors.Is(err, ErrStaleRequest):
		i.errorPage(w, r, "saml_request_invalid", samlFailureReason(err), err)
	default:
		// Unexpected (e.g. DB unavailable, decompression-internal, XML library
		// error). Fail closed with a server error.
		i.errorPage(w, r, "server_error", samlFailureReason(err), err)
	}
}

// writeAutoPost renders the self-submitting POST-binding form carrying the
// base64 SAMLResponse (and echoed RelayState, if present) to the SP's ACS.
func (i *IdP) writeAutoPost(w http.ResponseWriter, acsURL string, respXML []byte, relayState string) {
	data := autoPostData{
		ACSURL:        acsURL,
		SAMLResponse:  base64.StdEncoding.EncodeToString(respXML),
		RelayState:    relayState,
		HasRelayState: relayState != "",
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Defensive: this is sensitive (carries a signed assertion); never cache.
	w.Header().Set("Cache-Control", "no-store")
	if err := autoPostFormTmpl.Execute(w, data); err != nil {
		// Headers (and likely some body) are already written; we can only log
		// via a best-effort fallback. There is nothing further to send.
		return
	}
}

// buildStatusResponse builds, signs, and serializes a SAML Response that carries
// ONLY a Status (no Assertion) — used for terminal non-success answers such as
// NoPassive. It reuses the buildResponse build/sign/serialize pattern: emit the
// crewjam Response element (Issuer + Status, no Assertion), sign it via
// signElement, and serialize the resulting etree document to wire bytes.
func (i *IdP) buildStatusResponse(ctx context.Context, acsURL, inResponseTo, topStatus, subStatus string) ([]byte, error) {
	priv, certDER, _, ok := i.keys.signingKey(ctx)
	if !ok {
		return nil, errNoSigningKey
	}

	responseID, err := newSAMLID()
	if err != nil {
		return nil, err
	}

	response := crewjam.Response{
		ID:           responseID,
		InResponseTo: inResponseTo,
		Version:      "2.0",
		IssueInstant: time.Now(),
		Destination:  acsURL,
		Issuer:       &crewjam.Issuer{Value: i.entityID()},
		Status: crewjam.Status{
			StatusCode: crewjam.StatusCode{
				Value: topStatus,
				StatusCode: &crewjam.StatusCode{
					Value: subStatus,
				},
			},
		},
		Assertion: nil,
	}

	responseEl := response.Element()
	signedResponse, err := signElement(responseEl, priv, certDER)
	if err != nil {
		return nil, err
	}

	doc := etree.NewDocument()
	doc.SetRoot(signedResponse)
	return doc.WriteToBytes()
}
