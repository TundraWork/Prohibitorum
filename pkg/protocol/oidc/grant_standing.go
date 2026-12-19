package oidc

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"prohibitorum/pkg/appaccess"
	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/db"
)

// A grant — a refresh family or an access token — was checked when it was
// issued. These are the checks it must still pass each time it is used
// (refresh, userinfo, introspection), kept in one place so the three
// endpoints cannot disagree about whether a grant still stands.

// grantRefusal says why a grant no longer stands. The endpoint answers in its
// own terms (invalid_grant, invalid_token, inactive) and audits event and
// reason with detail.
type grantRefusal struct {
	event  string
	reason string
	desc   string // the invalid_grant description the token endpoint sends
	detail map[string]any
}

// grantCheckError is a lookup that failed: no decision was made, so nothing is
// revoked. desc is the server_error description the token endpoint sends.
type grantCheckError struct {
	desc string
	err  error
}

func (e *grantCheckError) Error() string { return e.desc + ": " + e.err.Error() }
func (e *grantCheckError) Unwrap() error { return e.err }

func refused(reason, desc string) *grantRefusal {
	return &grantRefusal{event: audit.EventFail, reason: reason, desc: desc}
}

// grantAccess is what the grant may still be served with.
type grantAccess struct {
	decision appaccess.Decision
	scope    []string // the granted scope the client is still allowed
}

// checkGrantAccess re-evaluates the application's access policy and, for a
// client that asks for consent, the account's consent: a user who removed the
// application from their connected applications withdrew it, and every scope
// served must still be among those consented to.
func (p *Provider) checkGrantAccess(ctx context.Context, accountID int32, client db.OidcClient, granted []string) (grantAccess, *grantRefusal, error) {
	decision, err := p.evaluateOIDCAccess(ctx, accountID, client.ClientID)
	if err != nil {
		return grantAccess{}, nil, &grantCheckError{"could not evaluate access", err}
	}
	if !decision.Allowed {
		return grantAccess{}, &grantRefusal{
			event: audit.EventAccessDenied, reason: appAccessAuditReason(decision.Source),
			desc: "not authorized for this application",
		}, nil
	}
	scope := allowedGrantScope(granted, client.AllowedScopes)
	if client.RequireConsent {
		consented, err := p.queries.GetConsent(ctx, db.GetConsentParams{AccountID: accountID, ClientID: client.ClientID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return grantAccess{}, nil, &grantCheckError{"could not load consent", err}
		}
		for _, s := range scope {
			if !slices.Contains(consented, s) {
				return grantAccess{}, refused("consent_withdrawn", "the user no longer consents to this application"), nil
			}
		}
	}
	return grantAccess{decision: decision, scope: scope}, nil, nil
}

// accessTokenStands re-checks an access token issued to client for acct (an
// account the caller has resolved, found enabled and let past maintenance):
// the sign-in it came from has not been revoked, and checkGrantAccess.
func (p *Provider) accessTokenStands(ctx context.Context, acct db.Account, client db.OidcClient, claims map[string]any) (grantAccess, *grantRefusal, error) {
	if sid, _ := claims["sid"].(string); sid != "" {
		live, err := p.signInSessionLive(ctx, sid)
		if err != nil {
			return grantAccess{}, nil, &grantCheckError{"could not verify session", err}
		}
		if !live {
			return grantAccess{}, refused("session_revoked", "originating session is no longer valid"), nil
		}
	}
	var granted []string
	if s, ok := claims["scope"].(string); ok {
		granted = strings.Fields(s)
	}
	return p.checkGrantAccess(ctx, acct.ID, client, granted)
}

// familyStanding is what a refresh family that still stands is served with.
type familyStanding struct {
	acct db.Account
	grantAccess
}

// familyIssuedTo reports whether fam was issued to this instance of client: a
// client deleted and created again under the same client_id is a different
// application, and its predecessor's grants are not its own. A family from
// before the instance was recorded is compared by age instead: it cannot be
// older than the client that issued it.
func familyIssuedTo(fam *refreshFamily, client db.OidcClient) bool {
	if fam.ClientID != client.ClientID {
		return false
	}
	if fam.ClientCreatedAt != 0 {
		return fam.ClientCreatedAt == client.CreatedAt.Time.UnixMicro()
	}
	return !fam.CreatedAt.Before(client.CreatedAt.Time)
}

// familyStands re-checks a refresh family presented by client: the client it
// was issued to, the account, the sign-in session, the personal access token
// it was issued to, the access policy and consent, its identity providers and
// the scope the client may still refresh. The order fixes which refusal a
// family failing several checks is audited with.
func (p *Provider) familyStands(ctx context.Context, fam *refreshFamily, client db.OidcClient) (familyStanding, *grantRefusal, error) {
	// Client binding (RFC 6749 §6): a refresh token presented by a client other
	// than the one it was issued to is anomalous.
	if fam.ClientID != client.ClientID {
		return familyStanding{}, refused("code_client_mismatch", "client mismatch"), nil
	}
	if !familyIssuedTo(fam, client) {
		return familyStanding{}, refused("client_replaced", "the client this grant was issued to no longer exists"), nil
	}
	// A disabled account's family must die so the long-lived grant cannot
	// outlive the account's standing.
	acct, err := p.queries.GetAccountByID(ctx, fam.AccountID)
	if err != nil {
		return familyStanding{}, refused("account_deleted", "account not found"), nil
	}
	if acct.Disabled {
		return familyStanding{}, refused("account_disabled", "account disabled"), nil
	}
	// The KV entry is the authoritative live marker — PG session rows persist
	// (soft-deleted) after revocation — and a session that expired ends the
	// family too.
	if p.sessions != nil && fam.SessionID != "" {
		live, err := p.sessions.IsSessionIDLive(ctx, fam.AccountID, fam.SessionID)
		if err != nil {
			return familyStanding{}, nil, &grantCheckError{"could not verify session", err}
		}
		if !live {
			return familyStanding{}, refused("session_revoked", "originating session is no longer valid"), nil
		}
	}
	// A family issued to a personal access token ends with that token.
	if fam.PATID != 0 {
		ok, reason, err := p.patStillGrants(ctx, fam.PATID, fam.AccountID, client.ClientID)
		if err != nil {
			return familyStanding{}, nil, &grantCheckError{"could not verify personal access token", err}
		}
		if !ok {
			return familyStanding{}, refused(reason, "personal access token is no longer valid for this application"), nil
		}
	}
	access, refusal, err := p.checkGrantAccess(ctx, fam.AccountID, client, fam.Scope)
	if refusal != nil || err != nil {
		return familyStanding{}, refusal, err
	}
	// A granted identity:<slug> whose provider has been deleted can no longer
	// be served. A provider re-created under the same slug before the next
	// refresh is a recovery path, not a new grant, so the check is by slug.
	deletedSlug, err := p.deletedIdentityProvider(ctx, fam.Scope)
	if err != nil {
		return familyStanding{}, nil, &grantCheckError{"could not check identity providers", err}
	}
	if deletedSlug != "" {
		r := refused("identity_provider_deleted", "identity provider "+deletedSlug+" no longer exists")
		r.detail = map[string]any{"provider": deletedSlug}
		return familyStanding{}, r, nil
	}
	// Once openid or offline_access is taken off the client the grant cannot
	// be refreshed at all. This runs after the provider check so a deleted
	// provider, whose deletion also takes its scope off the client, is still
	// named in the refusal.
	if !refreshableScope(access.scope) {
		return familyStanding{}, refused("scope_not_allowed", "the client is no longer allowed to refresh this grant"), nil
	}
	return familyStanding{acct: acct, grantAccess: access}, nil, nil
}
