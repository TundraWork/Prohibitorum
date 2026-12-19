package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/db"
)

const (
	PrincipalSourceSub           = "sub"
	PrincipalSourceUsername      = "username"
	PrincipalSourceVerifiedEmail = "verified_email"

	// internalAccountClaim names the account an ID or access token was
	// issued for, whatever the client's principal source puts in sub, so the
	// provider can find it again (userinfo, introspection, id_token_hint). It
	// carries the account's oidc_subject, a random UUID: nothing about the
	// account directory can be read from it.
	internalAccountClaim = "urn:prohibitorum:account"
	// legacyAccountIDClaim carried the sequential account id in tokens issued
	// before internalAccountClaim; still read so those resolve until they
	// lapse.
	legacyAccountIDClaim = "urn:prohibitorum:account_id"
)

var (
	errPrincipalUnavailable = errors.New("oidc: configured principal is unavailable")
	claimAliasNamePattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
)

// reservedClaimNames are the claims an alias may not write. An alias adds a
// claim under a new name; it never replaces one that identifies the user or
// carries their authorization, because its source can be the display name the
// user edits freely: `email` (with `email_verified` still true),
// `preferred_username`, `role` or `groups` taken from it would let any member
// claim another identity at the application (PHB-208). Migration 062 removed
// stored aliases with these names; decodeClaimAliases rejects them at issuance.
var reservedClaimNames = map[string]struct{}{
	"iss": {}, "sub": {}, "aud": {}, "exp": {}, "iat": {},
	"auth_time": {}, "sid": {}, "amr": {}, "nonce": {},
	"acr": {}, "at_hash": {}, "azp": {}, internalAccountClaim: {}, legacyAccountIDClaim: {},
	"identities": {},
	"email": {}, "email_verified": {}, "preferred_username": {}, "username": {},
	"role": {}, "groups": {}, "attributes": {},
}

var aliasSources = map[string]struct{}{
	"name": {}, "preferred_username": {}, "email": {}, "picture": {},
}

func validPrincipalSource(source string) bool {
	switch source {
	case PrincipalSourceSub, PrincipalSourceUsername, PrincipalSourceVerifiedEmail:
		return true
	default:
		return false
	}
}

func ValidPrincipalSource(source string) bool { return validPrincipalSource(source) }

func oidcPrincipalSource(source string) string {
	if source == "" {
		return PrincipalSourceSub
	}
	return source
}

func forwardAuthPrincipalSource(source string) string {
	if source == "" {
		return PrincipalSourceUsername
	}
	return source
}

func validateClaimAliases(aliases map[string]string) error {
	for name, source := range aliases {
		if !claimAliasNamePattern.MatchString(name) {
			return fmt.Errorf("invalid claim alias name %q", name)
		}
		if _, reserved := reservedClaimNames[name]; reserved {
			return fmt.Errorf("reserved claim alias name %q", name)
		}
		if _, ok := aliasSources[source]; !ok {
			return fmt.Errorf("invalid claim alias source %q", source)
		}
	}
	return nil
}

func ValidateClaimAliases(aliases map[string]string) error { return validateClaimAliases(aliases) }

func decodeClaimAliases(raw []byte) (map[string]string, error) {
	if len(raw) == 0 {
		return map[string]string{}, nil
	}
	aliases := map[string]string{}
	if err := json.Unmarshal(raw, &aliases); err != nil {
		return nil, fmt.Errorf("decode claim aliases: %w", err)
	}
	if err := validateClaimAliases(aliases); err != nil {
		return nil, err
	}
	return aliases, nil
}

// resolvePrincipal computes the configured public identifier from current
// account data. The verified_email source is the account's primary address:
// the verified-uniqueness index guarantees no other account holds it, so the
// historical uniqueness count is gone. Changing the primary changes what
// email-keyed applications see as the subject.
func resolvePrincipal(ctx context.Context, q db.Querier, account db.Account, source string) (string, error) {
	switch source {
	case PrincipalSourceSub:
		if subject := subjectOf(account); subject != "" {
			return subject, nil
		}
	case PrincipalSourceUsername:
		if username := strings.TrimSpace(account.Username); username != "" {
			return username, nil
		}
	case PrincipalSourceVerifiedEmail:
		primary, err := q.GetAccountPrimaryEmail(ctx, account.ID)
		if err == nil && strings.TrimSpace(primary) != "" {
			return primary, nil
		}
	default:
		return "", fmt.Errorf("oidc: invalid principal source %q", source)
	}
	return "", errPrincipalUnavailable
}

func claimAliasSnapshot(account db.Account, primaryEmail string, scope []string, origin string) map[string]any {
	values := map[string]any{}
	if hasScope(scope, "profile") {
		profile := profileClaims(account, origin)
		for _, name := range []string{"name", "preferred_username", "picture"} {
			if value, ok := profile[name]; ok {
				values[name] = value
			}
		}
	}
	if hasScope(scope, "email") {
		if value, ok := emailClaims(primaryEmail)["email"]; ok {
			values["email"] = value
		}
	}
	return values
}

func applyClaimAliases(claims map[string]any, account db.Account, primaryEmail string, scope []string, origin string, aliases map[string]string) {
	values := claimAliasSnapshot(account, primaryEmail, scope, origin)
	for name, source := range aliases {
		if value, ok := values[source]; ok {
			claims[name] = value
		}
	}
}

// namesAccount reports whether claims carry an account reference
// accountFromTokenClaims can resolve without sub.
func namesAccount(claims map[string]any) bool {
	if s, _ := claims[internalAccountClaim].(string); s != "" {
		return true
	}
	_, ok := legacyAccountID(claims)
	return ok
}

func legacyAccountID(claims map[string]any) (int32, bool) {
	value, ok := claims[legacyAccountIDClaim]
	if !ok {
		return 0, false
	}
	switch id := value.(type) {
	case float64:
		if id > 0 && id <= float64(^uint32(0)>>1) && id == float64(int32(id)) {
			return int32(id), true
		}
	case int32:
		return id, id > 0
	case int:
		if id > 0 && int64(id) <= int64(^uint32(0)>>1) {
			return int32(id), true
		}
	}
	return 0, false
}

func accountFromTokenClaims(ctx context.Context, q db.Querier, claims map[string]any) (db.Account, error) {
	if ref, _ := claims[internalAccountClaim].(string); ref != "" {
		var subject pgtype.UUID
		if subject.Scan(ref) != nil {
			return db.Account{}, errPrincipalUnavailable
		}
		return q.GetAccountByOIDCSubject(ctx, subject)
	}
	if accountID, ok := legacyAccountID(claims); ok {
		return q.GetAccountByID(ctx, accountID)
	}
	sub, _ := claims["sub"].(string)
	var subject pgtype.UUID
	if sub == "" || subject.Scan(sub) != nil {
		return db.Account{}, errPrincipalUnavailable
	}
	return q.GetAccountByOIDCSubject(ctx, subject)
}
