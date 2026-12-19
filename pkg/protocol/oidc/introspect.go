package oidc

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/credential/password"
)

// writeIntrospectionInactive renders the RFC 7662 §2.2 inactive response:
// `{"active":false}` with no other members. Every failure path (bad token,
// expired, not owned by the caller, unknown) collapses to this so the endpoint
// never leaks why a token is not active.
func writeIntrospectionInactive(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"active": false})
}

// HandleIntrospect implements OAuth 2.0 Token Introspection (RFC 7662) at
// POST /oauth/introspect. The caller authenticates as a client; it may only
// introspect tokens issued to itself. An access JWT is verified and
// revocation-checked; a refresh token is resolved (without consuming it) via
// the family store. Anything unverifiable, expired, revoked, or owned by a
// different client returns `{"active":false}`.
func (p *Provider) HandleIntrospect(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !parseClientForm(w, r) {
		return
	}

	client, err := authenticateClient(ctx, p.queries, r)
	if errors.Is(err, password.ErrBusy) {
		writeBusy(w, r)
		return
	}
	if err != nil {
		// Introspection requires client authentication (RFC 7662 §2.1).
		writeInvalidClient(w, r, "client authentication failed")
		return
	}

	// RFC 7662 §2.1: introspection callers must authenticate. A public
	// (none-auth) client cannot, so it may not introspect (mainstream OP
	// behavior; spec D7). Revocation (RFC 7009) still permits public clients to
	// revoke their own tokens — that path (revoke.go) is unchanged.
	if client.ClientAuthMethod == "none" {
		writeInvalidClient(w, r, "public clients may not introspect tokens")
		return
	}

	token := r.PostForm.Get("token")
	if token == "" {
		writeIntrospectionInactive(w)
		return
	}

	// Try the token as an access JWT first. token_type_hint is advisory only;
	// we always fall through to the refresh-token path on any failure.
	if claims, err := p.validateAccessToken(ctx, token); err == nil {
		// Ownership: a client may only introspect its own tokens. A mismatch is
		// reported as inactive rather than as an error.
		if cid, _ := claims["client_id"].(string); cid == client.ClientID {
			acct, accountErr := accountFromTokenClaims(ctx, p.queries, claims)
			if accountErr != nil || acct.Disabled {
				writeIntrospectionInactive(w)
				return
			}
			if p.maintenanceDenies(ctx, acct) {
				p.refuseForMaintenance(w, r, acct, map[string]any{"client_id": client.ClientID, "token_type": "access_token"})
				return
			}
			// A token whose grant no longer stands is inactive here exactly
			// when userinfo refuses it.
			access, refusal, standErr := p.accessTokenStands(ctx, acct, client, claims)
			if refusal != nil {
				acctID := acct.ID
				audit.RecordOrLog(ctx, p.audit, audit.Record{
					AccountID: &acctID, Factor: audit.FactorOIDCClient, Event: refusal.event,
					Detail: map[string]any{"reason": refusal.reason, "client_id": client.ClientID, "principal_kind": "introspection", "token_type": "access_token"},
				})
			}
			if refusal != nil || standErr != nil {
				writeIntrospectionInactive(w)
				return
			}
			subject, subjectErr := resolvePrincipal(ctx, p.queries, acct, oidcPrincipalSource(client.PrincipalSource))
			if subjectErr != nil {
				writeIntrospectionInactive(w)
				return
			}
			resp := map[string]any{
				"active":     true,
				"token_type": "access_token",
				"client_id":  claims["client_id"],
				"sub":        subject,
			}
			if _, ok := claims["scope"].(string); ok {
				resp["scope"] = strings.Join(access.scope, " ")
			}
			if v, ok := claims["exp"]; ok {
				resp["exp"] = v
			}
			if v, ok := claims["iat"]; ok {
				resp["iat"] = v
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		writeIntrospectionInactive(w)
		return
	}

	// Not a live access token: try it as a refresh token (read-only lookup).
	// A superseded (rotated-away) token still resolves to its live family — the
	// mapping is retained for /revoke + reuse detection — so we additionally
	// require it to be the family's active token (current, or in-window
	// previous) before reporting active, per RFC 7662 §2.2.
	//
	// A family the next refresh would refuse (familyStands) is inactive. The
	// lookup is read-only: introspection reports, the refresh revokes.
	if fam, ok := lookupRefresh(ctx, p.kv, token); ok && fam.ClientID == client.ClientID && fam.isActiveToken(token, time.Now()) {
		if acct, err := p.queries.GetAccountByID(ctx, fam.AccountID); err == nil && !acct.Disabled && p.maintenanceDenies(ctx, acct) {
			p.refuseForMaintenance(w, r, acct, map[string]any{"client_id": client.ClientID, "token_type": "refresh_token"})
			return
		}
		standing, refusal, err := p.familyStands(ctx, fam, client)
		if refusal != nil {
			acctID := fam.AccountID
			audit.RecordOrLog(ctx, p.audit, audit.Record{
				AccountID: &acctID, Factor: audit.FactorOIDCClient, Event: refusal.event,
				Detail: map[string]any{"reason": refusal.reason, "client_id": client.ClientID, "principal_kind": "introspection", "token_type": "refresh_token"},
			})
		}
		if refusal != nil || err != nil {
			writeIntrospectionInactive(w)
			return
		}
		subject, subjectErr := resolvePrincipal(ctx, p.queries, standing.acct, oidcPrincipalSource(client.PrincipalSource))
		if subjectErr != nil {
			writeIntrospectionInactive(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"active":     true,
			"token_type": "refresh_token",
			"client_id":  fam.ClientID,
			"scope":      strings.Join(standing.scope, " "),
			"sub":        subject,
		})
		return
	}

	writeIntrospectionInactive(w)
}
