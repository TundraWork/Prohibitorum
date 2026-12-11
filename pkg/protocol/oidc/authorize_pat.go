package oidc

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/credential/pat"
	"prohibitorum/pkg/db"
)

// patPrincipal is the live token a PAT-mode authorize request presented and the
// account that owns it.
type patPrincipal struct {
	Token   db.PersonalAccessToken
	Account db.Account
}

// authorizeUsesPAT reports whether r selects PAT mode. The header counts as
// present even when empty, so a malformed one never falls back to a cookie.
func authorizeUsesPAT(r *http.Request) bool {
	_, present := r.Header[http.CanonicalHeaderKey(pat.HeaderName)]
	return present
}

// authenticateAuthorizePAT resolves the token in the PAT header to a live token
// and an enabled owner. When it returns false the response is already written:
// 401 for a token that is not live, 503 when the lookup itself failed.
func (p *Provider) authenticateAuthorizePAT(w http.ResponseWriter, r *http.Request) (patPrincipal, bool) {
	ctx := r.Context()
	clientID := r.URL.Query().Get("client_id")
	fail := func(accountID *int32, reason string) {
		audit.RecordOrLog(ctx, p.audit, audit.Record{
			AccountID: accountID,
			Factor:    audit.FactorPAT,
			Event:     audit.EventFail,
			IP:        audit.ParseIPOrNil(p.auditIP(r)),
			UserAgent: r.UserAgent(),
			Detail:    map[string]any{"reason": reason, "client_id": clientID},
		})
		writeBearerError(w, r, http.StatusUnauthorized, "invalid token")
	}
	unavailable := func() {
		// A database failure says nothing about the token; reporting it as
		// invalid would prompt the client to discard a good credential.
		writeOIDCError(w, r, http.StatusServiceUnavailable, errCodeTemporarilyUnavailable, "token lookup unavailable")
	}

	raw, err := pat.ParseHeader(r.Header[http.CanonicalHeaderKey(pat.HeaderName)])
	if err != nil {
		writeBearerError(w, r, http.StatusUnauthorized, "invalid token")
		return patPrincipal{}, false
	}
	token, err := p.queries.GetPATByTokenHash(ctx, pat.HashToken(raw))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			fail(nil, "pat_unknown")
		} else {
			unavailable()
		}
		return patPrincipal{}, false
	}
	acct, err := p.queries.GetAccountByID(ctx, token.AccountID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			fail(&token.AccountID, "account_missing")
		} else {
			unavailable()
		}
		return patPrincipal{}, false
	}
	if acct.Disabled {
		fail(&acct.ID, "account_disabled")
		return patPrincipal{}, false
	}
	return patPrincipal{Token: token, Account: acct}, true
}

// patGrantsClient reports whether the token may sign in to clientID: every
// level except selected_apps reaches whatever the owner can use, and
// selected_apps reaches only its listed applications.
func (p *Provider) patGrantsClient(ctx context.Context, t db.PersonalAccessToken, clientID string) (bool, error) {
	if pat.Access(t.Access).AllowsAllApps() {
		return true, nil
	}
	return p.queries.PATGrantsApp(ctx, db.PATGrantsAppParams{PatID: t.ID, ClientID: clientID})
}

// patIdentityMismatch reports why a PAT-mode request cannot be answered for the
// token's owner, as an OIDC error code and description, or "" when it can. A
// token is the owner's alone, so a request asking to choose an account, or
// hinting at another one, is refused rather than interpreted.
func (p *Provider) patIdentityMismatch(r *http.Request, owner db.Account, prompts []string) (code, desc string) {
	for _, pr := range prompts {
		if pr == "select_account" {
			return errCodeAccountSelectionRequired, "a personal access token cannot select an account"
		}
	}
	q := r.URL.Query()
	if hint := q.Get("id_token_hint"); hint != "" {
		if claims, err := p.verifyIDTokenHint(r.Context(), hint); err == nil {
			// A hint that names no account is ignored, as in the browser flow.
			if named, err := accountFromTokenClaims(r.Context(), p.queries, claims); err == nil && named.ID != owner.ID {
				return errCodeLoginRequired, "the token belongs to a different account"
			}
		}
	}
	if hint := q.Get("login_hint"); hint != "" && !p.accountAnswersTo(r.Context(), &owner, hint) {
		return errCodeLoginRequired, "the token belongs to a different account"
	}
	return "", ""
}

// patGrantDenied audits and writes the direct 403 for a token that may not
// sign in to clientID.
func (p *Provider) patGrantDenied(w http.ResponseWriter, r *http.Request, prin patPrincipal, clientID string) {
	acctID := prin.Account.ID
	audit.RecordOrLog(r.Context(), p.audit, audit.Record{
		AccountID: &acctID,
		Factor:    audit.FactorPAT,
		Event:     audit.EventFail,
		IP:        audit.ParseIPOrNil(p.auditIP(r)),
		UserAgent: r.UserAgent(),
		Detail:    map[string]any{"reason": "pat_app_not_granted", "client_id": clientID, "pat_id": prin.Token.ID},
	})
	writeOIDCError(w, r, http.StatusForbidden, errCodeAccessDenied, "the token is not allowed to sign in to this application")
}
