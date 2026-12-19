package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	acctpkg "prohibitorum/pkg/account"
	"prohibitorum/pkg/account/email"
	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	inviteenrollment "prohibitorum/pkg/credential/enrollment"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/textclean"
)

var ErrLocalUsernameRequired = errors.New("federation: local username required")

// ModesQueries is the narrow DB surface resolver.go needs. db.Queries (which
// implements db.Querier) satisfies it implicitly; tests inject a fake.
// Kept minimal so a fake test querier can be written by hand without
// stubbing the full ~70-method db.Querier interface.
type ModesQueries interface {
	GetAccountIdentityByIssuerSub(ctx context.Context, arg db.GetAccountIdentityByIssuerSubParams) (db.AccountIdentity, error)
	GetAccountByID(ctx context.Context, id int32) (db.Account, error)
	GetAccountByUsername(ctx context.Context, username string) (db.Account, error)
	InsertAccount(ctx context.Context, arg db.InsertAccountParams) (db.Account, error)
	InsertAccountIdentity(ctx context.Context, arg db.InsertAccountIdentityParams) (db.AccountIdentity, error)
	ConfirmAccountIdentity(ctx context.Context, id int64) error
	UpdateAccountDisplayName(ctx context.Context, arg db.UpdateAccountDisplayNameParams) error
	UpdateAccountIdentityVerifiedData(ctx context.Context, arg db.UpdateAccountIdentityVerifiedDataParams) error
	ConsumeInviteEnrollment(ctx context.Context, token string) (db.Enrollment, error)
	LockInviteEnrollmentForUpdate(ctx context.Context, token string) (db.Enrollment, error)
	AttachInviteIdentity(ctx context.Context, arg db.AttachInviteIdentityParams) (db.Enrollment, error)
	GetEnrollmentByToken(ctx context.Context, token string) (db.Enrollment, error)
	ApplyInvitationGroups(ctx context.Context, arg db.ApplyInvitationGroupsParams) ([]int32, error)
	// Email-write surface for absorbing verified upstream addresses into
	// account_email (PHB-148). AbsorbUpstream takes this whole block.
	GetAccountByIDForUpdate(ctx context.Context, id int32) (db.Account, error)
	CountAccountEmails(ctx context.Context, accountID int32) (int64, error)
	GetAccountEmailByAddress(ctx context.Context, arg db.GetAccountEmailByAddressParams) (db.GetAccountEmailByAddressRow, error)
	InsertAccountEmail(ctx context.Context, arg db.InsertAccountEmailParams) (db.AccountEmail, error)
	InsertAccountEmailVerified(ctx context.Context, arg db.InsertAccountEmailVerifiedParams) (db.AccountEmail, error)
	MarkAccountEmailVerified(ctx context.Context, arg db.MarkAccountEmailVerifiedParams) (int64, error)
	DeleteAccountEmail(ctx context.Context, arg db.DeleteAccountEmailParams) (int64, error)
	GetAccountEmail(ctx context.Context, arg db.GetAccountEmailParams) (db.GetAccountEmailRow, error)
	SetAccountPrimaryEmail(ctx context.Context, arg db.SetAccountPrimaryEmailParams) error
	ClearAccountPrimaryEmail(ctx context.Context, id int32) error
	PickFallbackPrimary(ctx context.Context, arg db.PickFallbackPrimaryParams) (db.PickFallbackPrimaryRow, error)
	CountVerifiedAccountEmailsByAddress(ctx context.Context, arg db.CountVerifiedAccountEmailsByAddressParams) (int64, error)
	GetAccountPrimaryEmail(ctx context.Context, id int32) (string, error)
}

// ResolveOutcome is the result of identity resolution.
type ResolveOutcome struct {
	AccountID  int32
	IdentityID int64
	ProviderID int64
	AMR        []string
	IsNew      bool
	Confirmed  bool
	// OfferLocalSignin is set only by the invite+provider provisioning path:
	// the freshly minted account has no local credentials, so after the
	// /welcome confirmation the SPA offers the one-time setup step.
	OfferLocalSignin bool
	// Enrollment carries the invitation grant for the verify-then-create
	// path: the snapshot landed on the invite, no account exists yet, and the
	// browser is sent to /enroll/{token} to finish creating the account.
	Enrollment *EnrollmentGrant
}

// Mode constants — must match upstream_idp.mode enum in the schema.
const (
	ModeAutoProvision = "auto_provision"
	ModeInviteOnly    = "invite_only"
	ModeLinkOnly      = "link_only"
)

type resolverProvider struct {
	ID                   int64
	Slug                 string
	DisplayName          string
	Mode                 string
	AllowedDomains       []string
	UsernameClaim        string
	RequireVerifiedEmail bool
}

func resolverProviderFromProvider(provider Provider) (resolverProvider, error) {
	var config struct {
		AllowedDomains       []string `json:"allowedDomains"`
		UsernameClaim        string   `json:"usernameClaim"`
		RequireVerifiedEmail bool     `json:"requireVerifiedEmail"`
	}
	if err := json.Unmarshal(provider.Config, &config); err != nil {
		return resolverProvider{}, fmt.Errorf("federation: decode provider config: %w", err)
	}
	if config.UsernameClaim == "" {
		config.UsernameClaim = "preferred_username"
	}
	return resolverProvider{
		ID:                   provider.ID,
		Slug:                 provider.Slug,
		DisplayName:          provider.DisplayName,
		Mode:                 provider.Mode,
		AllowedDomains:       append([]string(nil), config.AllowedDomains...),
		UsernameClaim:        config.UsernameClaim,
		RequireVerifiedEmail: config.RequireVerifiedEmail,
	}, nil
}

// Resolve is the entry point called by the callback handler. Given the
// upstream IdP row and the verified token claims, it returns the local
// account_id that should be signed in.
//
//  1. If an account_identity row already matches (iss, sub), sync any
//     drifted claims (display_name, upstream_email) and return existing
//     account_id with isNew=false.
//  2. Otherwise dispatch to the mode-specific policy: auto_provision,
//     invite_only (stub), or link_only.
//
// On success, Resolve emits an audit row. On rejection, the policy
// emits a fail row and Resolve returns the *authn.AuthError directly so
// the HTTP layer can map it to a status code + JSON body.
func Resolve(
	ctx context.Context,
	q ModesQueries,
	w audit.Writer,
	idp *Provider,
	identity *VerifiedIdentity,
	pool *pgxpool.Pool,
) (ResolveOutcome, error) {
	if idp == nil || identity == nil {
		return ResolveOutcome{}, errors.New("federation: Resolve: nil provider or identity")
	}
	upstreamData, err := ValidateUpstreamData(identity.UpstreamData)
	if err != nil {
		return ResolveOutcome{}, err
	}
	resolverIDP, err := resolverProviderFromProvider(*idp)
	if err != nil {
		return ResolveOutcome{}, err
	}
	cleaned := *identity
	cleaned.DisplayName = upstreamDisplayName(identity.DisplayName)
	return resolve(ctx, q, w, &resolverIDP, &cleaned, cleaned.Username, upstreamData, pool)
}

// upstreamDisplayName holds a provider's display name to the local rule
// (account.ValidateDisplayName) before any account is created or updated
// with it: control characters are dropped, the name is cut to 128 bytes on a
// character boundary and trimmed. A name with nothing left is empty, which
// every caller already replaces with the username.
func upstreamDisplayName(name string) string {
	return strings.TrimSpace(textclean.Line(name, maxDisplayNameBytes))
}

// maxDisplayNameBytes is account.ValidateDisplayName's length limit.
const maxDisplayNameBytes = 128

func resolve(
	ctx context.Context,
	q ModesQueries,
	w audit.Writer,
	idp *resolverProvider,
	identity *VerifiedIdentity,
	localUsername string,
	upstreamData []byte,
	pool *pgxpool.Pool,
) (ResolveOutcome, error) {
	if idp == nil || identity == nil {
		return ResolveOutcome{}, errors.New("federation: Resolve: nil provider or identity")
	}

	existing, err := q.GetAccountIdentityByIssuerSub(ctx, db.GetAccountIdentityByIssuerSubParams{
		UpstreamIss: identity.Issuer,
		UpstreamSub: identity.Subject,
	})
	switch {
	case err == nil:
		// Scope re-login to the IdP that minted the identity: one issuer = one
		// upstream_idp row. If the (iss,sub) identity is bound to a DIFFERENT row
		// — an admin configured two rows sharing an issuer_url — refuse to
		// re-login through this one, else a user provisioned via IdP-A could log
		// in against IdP-B's slug and dodge B's provisioning gates. T4.3c.
		if existing.UpstreamIdpID != idp.ID {
			audit.RecordOrLog(ctx, w, audit.Record{
				AccountID: new(existing.AccountID),
				Factor:    audit.FactorFederationOIDC,
				Event:     audit.EventFail,
				Detail: map[string]any{
					"reason":           "idp_mismatch_relogin",
					"idp_slug":         idp.Slug,
					"bound_idp_id":     existing.UpstreamIdpID,
					"attempted_idp_id": idp.ID,
					"iss":              identity.Issuer,
					"sub":              identity.Subject,
				},
			})
			return ResolveOutcome{}, authn.ErrFederationStateInvalid()
		}
		return resolveExisting(ctx, q, w, idp, &existing, identity, upstreamData, pool)
	case errors.Is(err, pgx.ErrNoRows):
		// Fall through to mode dispatch.
	default:
		return ResolveOutcome{}, fmt.Errorf("federation/oidc: lookup identity: %w", err)
	}

	switch idp.Mode {
	case ModeAutoProvision:
		return applyAutoProvision(ctx, q, w, idp, identity, localUsername, false, upstreamData, pool, false)
	case ModeInviteOnly, ModeLinkOnly:
		// Neither mode may create an account through the login entrypoint.
		// The audit reason keeps the modes distinguishable for operators;
		// the public error codes differ per mode (invite_required vs
		// link_required).
		return applyNoProvision(ctx, w, idp, identity)
	default:
		return ResolveOutcome{}, fmt.Errorf("federation/oidc: unknown idp.mode %q", idp.Mode)
	}
}

func resolveExisting(
	ctx context.Context,
	q ModesQueries,
	w audit.Writer,
	idp *resolverProvider,
	stored *db.AccountIdentity,
	identity *VerifiedIdentity,
	upstreamData []byte,
	pool *pgxpool.Pool,
) (ResolveOutcome, error) {
	return runProvisionTx(ctx, pool, q, w, func(qtx ModesQueries, txAudit audit.Writer, tx pgx.Tx) (ResolveOutcome, error) {
		if err := syncClaims(ctx, qtx, txAudit, tx, idp, stored, identity, upstreamData); err != nil {
			if ae := authn.AsAuthError(err); ae != nil && ae.Code == "bad_credentials" {
				audit.RecordOrLog(ctx, w, audit.Record{
					AccountID: new(stored.AccountID),
					Factor:    audit.FactorFederationOIDC,
					Event:     audit.EventFail,
					Detail: map[string]any{
						"reason":   "account_disabled",
						"idp_slug": idp.Slug,
						"iss":      identity.Issuer,
						"sub":      identity.Subject,
					},
				})
			}
			return ResolveOutcome{}, err
		}
		confirmed := stored.ConfirmedAt.Valid
		if confirmed {
			audit.RecordOrLog(ctx, txAudit, audit.Record{
				AccountID: new(stored.AccountID),
				Factor:    audit.FactorFederationOIDC,
				Event:     audit.EventUse,
				Detail:    useAuditDetail(idp, identity),
			})
		}
		return ResolveOutcome{
			AccountID:  stored.AccountID,
			IdentityID: stored.ID,
			ProviderID: idp.ID,
			AMR:        append([]string(nil), identity.AMR...),
			IsNew:      false,
			Confirmed:  confirmed,
		}, nil
	})
}

// applyAutoProvision creates a fresh local account from the upstream
// claims, gated by email_verified, allowed_domains, preferred_username
// presence, and a local username-collision check.
//
// The collision-check + InsertAccount + InsertAccountIdentity sequence
// runs inside a single transaction via runProvisionTx, so a 23505
// surfacing from a concurrent same-username or same-(iss,sub) callback
// rolls back cleanly — no orphan account row, no burned username slot.
// The 23505 paths surface as ErrUsernameCollision / ErrInviteRequired
// (not raw wrapped 500s) so the HTTP layer can map them correctly.
//
// pool is nil-safe: in tests, runProvisionTx passes the existing querier
// through with no transactional semantics (call order is what's asserted).
func applyAutoProvision(
	ctx context.Context,
	q ModesQueries,
	w audit.Writer,
	idp *resolverProvider,
	identity *VerifiedIdentity,
	localUsername string,
	requireLocalUsername bool,
	upstreamData []byte,
	pool *pgxpool.Pool,
	refuseNewAccount bool,
) (ResolveOutcome, error) {
	username := localUsername
	displayName := identity.DisplayName
	email := identityEmail(identity)
	if displayName == "" {
		displayName = username
	}

	return runProvisionTx(ctx, pool, q, w, func(qtx ModesQueries, txAudit audit.Writer, tx pgx.Tx) (ResolveOutcome, error) {
		finalIdentity, err := qtx.GetAccountIdentityByIssuerSub(ctx, db.GetAccountIdentityByIssuerSubParams{
			UpstreamIss: identity.Issuer,
			UpstreamSub: identity.Subject,
		})
		switch {
		case err == nil:
			if finalIdentity.UpstreamIdpID != idp.ID {
				audit.RecordOrLog(ctx, w, audit.Record{
					AccountID: new(finalIdentity.AccountID),
					Factor:    audit.FactorFederationOIDC,
					Event:     audit.EventFail,
					Detail: map[string]any{
						"reason":           "idp_mismatch_relogin",
						"idp_slug":         idp.Slug,
						"bound_idp_id":     finalIdentity.UpstreamIdpID,
						"attempted_idp_id": idp.ID,
						"iss":              identity.Issuer,
						"sub":              identity.Subject,
					},
				})
				return ResolveOutcome{}, authn.ErrFederationStateInvalid()
			}
			if err := syncClaims(ctx, qtx, txAudit, tx, idp, &finalIdentity, identity, upstreamData); err != nil {
				if ae := authn.AsAuthError(err); ae != nil && ae.Code == "bad_credentials" {
					audit.RecordOrLog(ctx, w, audit.Record{
						AccountID: new(finalIdentity.AccountID),
						Factor:    audit.FactorFederationOIDC,
						Event:     audit.EventFail,
						Detail: map[string]any{
							"reason":   "account_disabled",
							"idp_slug": idp.Slug,
							"iss":      identity.Issuer,
							"sub":      identity.Subject,
						},
					})
				}
				return ResolveOutcome{}, err
			}
			confirmed := finalIdentity.ConfirmedAt.Valid
			if confirmed {
				audit.RecordOrLog(ctx, txAudit, audit.Record{
					AccountID: new(finalIdentity.AccountID),
					Factor:    audit.FactorFederationOIDC,
					Event:     audit.EventUse,
					Detail:    useAuditDetail(idp, identity),
				})
			}
			return ResolveOutcome{
				AccountID: finalIdentity.AccountID, IdentityID: finalIdentity.ID,
				ProviderID: idp.ID, AMR: append([]string(nil), identity.AMR...),
				Confirmed: confirmed,
			}, nil
		case !errors.Is(err, pgx.ErrNoRows):
			return ResolveOutcome{}, fmt.Errorf("federation: authoritative identity lookup: %w", err)
		}
		// Provisioning gates apply only after the authoritative lookup proves
		// this identity is still unknown. Existing identities must remain able
		// to sign in when upstream claims later drift outside provisioning
		// policy.
		if requireLocalUsername && username == "" {
			return ResolveOutcome{}, ErrLocalUsernameRequired
		}
		// A domain list admits addresses the upstream has verified: an
		// unverified address is whatever the person typed there.
		if (idp.RequireVerifiedEmail || len(idp.AllowedDomains) > 0) && !identity.EmailVerified {
			emitFail(ctx, w, idp, identity, "email_not_verified", nil)
			return ResolveOutcome{}, authn.ErrEmailNotVerified()
		}
		if len(idp.AllowedDomains) > 0 && !domainAllowed(email, idp.AllowedDomains) {
			emitFail(ctx, w, idp, identity, "domain_not_allowed", nil)
			return ResolveOutcome{}, authn.ErrInviteRequired()
		}
		if username == "" {
			return ResolveOutcome{}, fmt.Errorf("federation/oidc: upstream provided no %q claim (idp=%q, sub=%q)", idp.UsernameClaim, idp.Slug, identity.Subject)
		}
		if err := acctpkg.ValidateUsername(username); err != nil {
			return ResolveOutcome{}, err
		}
		// Username collision check. We don't try to merge — admin must
		// resolve manually (rename, link, or reject). READ COMMITTED
		// means another tx can still claim the same username between
		// this check and our InsertAccount below; the 23505 mapping
		// after InsertAccount catches that race.
		if _, err := qtx.GetAccountByUsername(ctx, username); err == nil {
			// Failure audits MUST use the OUTER writer (w), not txAudit:
			// returning an error here rolls back the tx, and a tx-scoped
			// audit row would roll back with it — losing the forensic
			// record of the rejected sign-in. The outer writer commits on
			// its own pooled connection, independent of this rollback.
			emitFail(ctx, w, idp, identity, "username_collision", map[string]any{
				"username": username,
			})
			return ResolveOutcome{}, authn.ErrUsernameCollision()
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return ResolveOutcome{}, fmt.Errorf("federation/oidc: check username collision: %w", err)
		}

		// The browser cannot take another account, so creating one now would
		// leave it unable to sign in (PHB-285).
		if refuseNewAccount {
			return ResolveOutcome{}, authn.ErrAccountLimitReached()
		}
		handle, err := acctpkg.GenerateUserHandle()
		if err != nil {
			return ResolveOutcome{}, fmt.Errorf("federation/oidc: generate webauthn user handle: %w", err)
		}

		acct, err := qtx.InsertAccount(ctx, db.InsertAccountParams{
			Username:           username,
			DisplayName:        displayName,
			WebauthnUserHandle: handle,
			Role:               "user",
			Attributes:         []byte("{}"),
			Disabled:           false,
		})
		if err != nil {
			if isUniqueViolation(err) {
				// Lost the race against a concurrent same-username insert
				// (auto_provision callback, invite redemption, or a local
				// register). Emit a clean username_collision audit + AuthError
				// instead of a wrapped 500. Outer writer (w) so the audit
				// survives the tx rollback triggered by the error return.
				emitFail(ctx, w, idp, identity, "username_collision", map[string]any{
					"username": username,
				})
				return ResolveOutcome{}, authn.ErrUsernameCollision()
			}
			return ResolveOutcome{}, fmt.Errorf("federation/oidc: insert account: %w", err)
		}
		// PHB-148: a verified upstream address becomes an account_email row
		// (and the first one primary) right after the insert, same tx. The
		// audit goes through txAudit: the account row is uncommitted, so the
		// pool-level writer's FK check would fail and drop the row.
		if email != "" && identity.EmailVerified {
			absorbUpstream(ctx, qtx, tx, txAudit, idp, identity, acct.ID, email)
		}

		ident, err := qtx.InsertAccountIdentity(ctx, db.InsertAccountIdentityParams{
			AccountID:     acct.ID,
			UpstreamIdpID: idp.ID,
			UpstreamIss:   identity.Issuer,
			UpstreamSub:   identity.Subject,
			UpstreamEmail: pgtype.Text{String: email, Valid: email != ""},
			UpstreamData:  upstreamData,
		})
		if err != nil {
			if isUniqueViolation(err) {
				// Lost the race on (upstream_iss, upstream_sub) — another
				// concurrent callback for the same upstream identity bound
				// it to a different account between Resolve's lookup and
				// this insert. Collapse onto invite_required (same anti-
				// enumeration treatment as LinkCallback's link_conflict).
				// Tx rollback drops the just-inserted account row above; the
				// fail audit uses the outer writer (w) so it survives.
				emitFail(ctx, w, idp, identity, "identity_conflict", nil)
				return ResolveOutcome{}, authn.ErrInviteRequired()
			}
			return ResolveOutcome{}, fmt.Errorf("federation/oidc: insert account_identity: %w", err)
		}

		// Audit MUST be emitted via the tx-scoped Writer (txAudit) so the
		// credential_event.account_id FK to account.id resolves: the
		// outer-pool Writer would race the FK check against the
		// uncommitted account row (different connection, MVCC snapshot
		// doesn't yet see InsertAccount above) and fail silently. Same
		// invariant as applyInviteProvision.
		audit.RecordOrLog(ctx, txAudit, audit.Record{
			AccountID: new(acct.ID),
			Factor:    audit.FactorFederationOIDC,
			Event:     audit.EventRegister,
			Detail: map[string]any{
				"idp_slug": idp.Slug,
				"iss":      identity.Issuer,
				"sub":      identity.Subject,
				"mode":     ModeAutoProvision,
			},
		})
		audit.RecordOrLog(ctx, txAudit, audit.Record{
			AccountID: new(acct.ID),
			Factor:    audit.FactorFederationOIDC,
			Event:     audit.EventUse,
			Detail:    useAuditDetail(idp, identity),
		})
		// PENDING by design: the inserted identity has confirmed_at=NULL, so the
		// HTTP layer routes to /welcome and issues no session until the user
		// confirms (Task 6). IdentityID is the row to confirm on YES.
		return ResolveOutcome{
			AccountID:  acct.ID,
			IdentityID: ident.ID,
			ProviderID: idp.ID,
			AMR:        append([]string(nil), identity.AMR...),
			IsNew:      true,
			Confirmed:  false,
		}, nil
	})
}

// applyInviteProvision implements the invite + provider registration flow,
// mirroring applyAutoProvision's transaction structure with the invite
// replacing its free-authorization checks:
//
//  1. an authoritative (iss, sub) lookup inside the tx — a hit means the
//     upstream identity is already bound to some account, which is refused
//     (identity_conflict). Deliberately NOT applyAutoProvision's
//     sign-into-the-existing-account branch: the invite's template_role and
//     template_attributes must not be silently dropped;
//  2. the atomic invite consume (ConsumeInviteEnrollment) — the
//     authorization decision itself, replacing require_verified_email and
//     allowed_domains;
//  3. username and display name taken from the upstream claims, exactly as
//     auto_provision does (same validate + collision handling, word for
//     word);
//  4. role and attributes from the invite template — the one extra power an
//     invite has over free auto-provisioning;
//  5. the new identity row stays UNCONFIRMED (no in-tx ConfirmAccountIdentity,
//     no session): the HTTP layer signs a confirmation grant and routes the
//     user through /welcome.
//
// Every failure inside the tx rolls the consume back, so the invite stays
// redeemable once the underlying problem (provider misconfiguration,
// username collision, conflicting binding) is resolved by an admin.
//
// pool is nil-safe: in tests the fake querier carries through with no
// transactional semantics (the call order is what's asserted).
func applyInviteProvision(
	ctx context.Context,
	q ModesQueries,
	w audit.Writer,
	idp *resolverProvider,
	identity *VerifiedIdentity,
	enrollmentToken string,
	upstreamData []byte,
	pool *pgxpool.Pool,
	refuseNewAccount bool,
) (ResolveOutcome, error) {
	return runProvisionTx(ctx, pool, q, w, func(qtx ModesQueries, txAudit audit.Writer, tx pgx.Tx) (ResolveOutcome, error) {
		// One authoritative identity lookup inside the tx (same shape as
		// applyAutoProvision). A concurrent callback may have bound this
		// (iss, sub) since begin — refuse instead of silently logging the
		// user into an account the invite never minted.
		existing, err := qtx.GetAccountIdentityByIssuerSub(ctx, db.GetAccountIdentityByIssuerSubParams{
			UpstreamIss: identity.Issuer,
			UpstreamSub: identity.Subject,
		})
		switch {
		case err == nil:
			emitFail(ctx, w, idp, identity, "identity_conflict", map[string]any{
				"bound_account_id": existing.AccountID,
			})
			return ResolveOutcome{}, authn.ErrFederationIdentityConflict(idp.Slug, idp.DisplayName)
		case !errors.Is(err, pgx.ErrNoRows):
			return ResolveOutcome{}, fmt.Errorf("federation: authoritative identity lookup: %w", err)
		}

		// Refused before the consume so the invitation stays redeemable from
		// a browser that has room for the new account.
		if refuseNewAccount {
			return ResolveOutcome{}, authn.ErrAccountLimitReached()
		}

		// Atomic, intent-scoped consume — the UPDATE ... WHERE intent='invite'
		// AND consumed_at IS NULL AND expires_at > now() guarantees the row is a
		// redeemable INVITE at the instant we claim it. Restricting to
		// intent='invite' in SQL means a bootstrap/reset token can never be
		// marked consumed via this federation path, even if the begin-time intent
		// gate were ever bypassed (audit OIDCFED-2). Any "already consumed",
		// "expired", "wrong intent", or "token unknown" branch collapses onto
		// pgx.ErrNoRows.
		enr, err := qtx.ConsumeInviteEnrollment(ctx, enrollmentToken)
		if errors.Is(err, pgx.ErrNoRows) {
			emitFail(ctx, w, idp, identity, "invite_consumed_or_expired", nil)
			return ResolveOutcome{}, authn.ErrInviteRequired()
		}
		if err != nil {
			return ResolveOutcome{}, fmt.Errorf("federation/oidc: ConsumeInviteEnrollment: %w", err)
		}

		// Defense in depth: a BINDING-carrying invite must have been minted
		// for THIS IdP — it catches admin slug edits mid-flight, malformed flow
		// state, etc. An UNBOUND invite (boundInviteSlug "") is redeemable
		// through any provisioning-capable provider the invitee selected; the
		// begin-time gate (ProviderStore.InviteProvider) already rejected
		// link_only/disabled choices, and reads the binding the same way.
		if bound := boundInviteSlug(enr); bound != "" && bound != idp.Slug {
			emitFail(ctx, w, idp, identity, "invite_slug_mismatch", map[string]any{
				"enrollment_expected_slug": bound,
			})
			return ResolveOutcome{}, authn.ErrFederationInviteProviderMismatch(idp.Slug, idp.DisplayName)
		}

		username := identity.Username
		displayName := identity.DisplayName
		if displayName == "" {
			displayName = identity.Username
		}
		fixedUsername := enr.TemplateUsername.Valid
		if fixedUsername {
			username = enr.TemplateUsername.String
		}
		email := identityEmail(identity)

		// Failure audits below use the OUTER writer (w): the error return
		// rolls back the tx (un-doing ConsumeInviteEnrollment so the invite
		// stays redeemable), and a tx-scoped audit row would roll back with
		// it — losing the forensic record. The outer writer commits
		// independently. Identical reasoning to applyAutoProvision.
		//
		// Gate order matches applyAutoProvision word for word: validate the
		// upstream-provided username before the collision lookup. In
		// particular, a missing username_claim is a provider
		// misconfiguration (a server error, not
		// the user-facing invalid_username page) and must surface before any
		// collision semantics are consulted.
		if username == "" {
			return ResolveOutcome{}, fmt.Errorf("federation/oidc: upstream provided no %q claim (idp=%q, sub=%q)", idp.UsernameClaim, idp.Slug, identity.Subject)
		}
		if err := acctpkg.ValidateUsername(username); err != nil {
			return ResolveOutcome{}, err
		}
		if _, err := qtx.GetAccountByUsername(ctx, username); err == nil {
			emitFail(ctx, w, idp, identity, "username_collision", map[string]any{
				"username": username,
			})
			if fixedUsername {
				return ResolveOutcome{}, authn.ErrUsernameTaken()
			}
			return ResolveOutcome{}, authn.ErrUsernameCollision()
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return ResolveOutcome{}, fmt.Errorf("federation/oidc: check username collision: %w", err)
		}

		handle, err := acctpkg.GenerateUserHandle()
		if err != nil {
			return ResolveOutcome{}, fmt.Errorf("federation/oidc: generate webauthn user handle: %w", err)
		}

		attrs := []byte("{}")
		if len(enr.TemplateAttributes) > 0 {
			attrs = enr.TemplateAttributes
		}
		role := "user"
		if enr.TemplateRole.Valid && enr.TemplateRole.String != "" {
			role = enr.TemplateRole.String
		}

		acct, err := qtx.InsertAccount(ctx, db.InsertAccountParams{
			Username:           username,
			DisplayName:        displayName,
			WebauthnUserHandle: handle,
			Role:               role,
			Attributes:         attrs,
			Disabled:           false,
		})
		if err != nil {
			if isUniqueViolation(err) {
				// Lost the race against a concurrent insert for the same
				// username. Tx rollback un-does ConsumeInviteEnrollment, so
				// the invite is re-redeemable; outer writer (w) so the audit
				// survives the rollback.
				emitFail(ctx, w, idp, identity, "username_collision", map[string]any{
					"username": username,
				})
				if fixedUsername {
					return ResolveOutcome{}, authn.ErrUsernameTaken()
				}
				return ResolveOutcome{}, authn.ErrUsernameCollision()
			}
			return ResolveOutcome{}, fmt.Errorf("federation/oidc: insert account: %w", err)
		}
		// PHB-148: same as auto-provision — verified upstream email goes to
		// account_email, audited through txAudit for the same FK reason.
		if email != "" && identity.EmailVerified {
			absorbUpstream(ctx, qtx, tx, txAudit, idp, identity, acct.ID, email)
		}

		ident, err := qtx.InsertAccountIdentity(ctx, db.InsertAccountIdentityParams{
			AccountID:     acct.ID,
			UpstreamIdpID: idp.ID,
			UpstreamIss:   identity.Issuer,
			UpstreamSub:   identity.Subject,
			UpstreamEmail: pgtype.Text{String: email, Valid: email != ""},
			UpstreamData:  upstreamData,
		})
		if err != nil {
			if isUniqueViolation(err) {
				// (upstream_iss, upstream_sub) bound concurrently between
				// the authoritative lookup and this insert. Same collapse
				// onto invite_required; the rollback re-opens the invite.
				emitFail(ctx, w, idp, identity, "identity_conflict", nil)
				return ResolveOutcome{}, authn.ErrFederationIdentityConflict(idp.Slug, idp.DisplayName)
			}
			return ResolveOutcome{}, fmt.Errorf("federation/oidc: insert account_identity: %w", err)
		}
		if err := inviteenrollment.ApplyInvitationGroups(ctx, qtx, enr.GroupIds, acct.ID, enr.CreatedByAccountID); err != nil {
			return ResolveOutcome{}, err
		}

		// No ConfirmAccountIdentity here, by design: the /welcome gate is the
		// invitee's confirmation step ("is this me?"), and it is what lets a
		// declined invitation leave no session behind.
		//
		// Audit MUST be emitted via the tx-scoped Writer (txAudit) so the
		// credential_event.account_id FK to account.id resolves: the
		// outer-pool Writer would race the FK check against the
		// uncommitted account row (different connection, MVCC snapshot
		// doesn't yet see the InsertAccount above) and fail silently.
		audit.RecordOrLog(ctx, txAudit, audit.Record{
			AccountID: new(acct.ID),
			Factor:    audit.FactorFederationOIDC,
			Event:     audit.EventRegister,
			Detail: map[string]any{
				"idp_slug":       idp.Slug,
				"iss":            identity.Issuer,
				"sub":            identity.Subject,
				"mode":           idp.Mode,
				"reason":         "invite_provisioned",
				"username":       username,
				"fixed_username": fixedUsername,
				"group_ids":      append([]int32(nil), enr.GroupIds...),
			},
		})

		return ResolveOutcome{
			AccountID:        acct.ID,
			IdentityID:       ident.ID,
			ProviderID:       idp.ID,
			AMR:              append([]string(nil), identity.AMR...),
			IsNew:            true,
			Confirmed:        false,
			OfferLocalSignin: true,
		}, nil
	})
}

// attachInviteIdentity implements the verify-then-create invite path: the
// verified identity is written onto the invitation's federated_* columns, the
// invite is NOT consumed, and no account is created. The browser is sent to
// /enroll/{token} where the invitee finishes by setting a local credential;
// completion creates account + credential + confirmed identity atomically.
// A second verification overwrites the snapshot in place. The snapshot
// carries the verifying browser's digest: completion from any other browser
// treats the invite as unverified (PHB-207).
func attachInviteIdentity(
	ctx context.Context,
	q ModesQueries,
	w audit.Writer,
	idp *resolverProvider,
	identity *VerifiedIdentity,
	enrollmentToken string,
	browserDigest string,
	upstreamData []byte,
	pool *pgxpool.Pool,
) (ResolveOutcome, error) {
	if browserDigest == "" {
		return ResolveOutcome{}, errors.New("federation: invite identity snapshot needs the verifying browser")
	}
	return runProvisionTx(ctx, pool, q, w, func(qtx ModesQueries, txAudit audit.Writer, tx pgx.Tx) (ResolveOutcome, error) {
		// Authoritative identity lookup inside the tx, same as
		// applyInviteProvision: an (iss, sub) already bound to some account
		// refuses here rather than silently walking the invite into it later.
		if _, err := qtx.GetAccountIdentityByIssuerSub(ctx, db.GetAccountIdentityByIssuerSubParams{
			UpstreamIss: identity.Issuer,
			UpstreamSub: identity.Subject,
		}); err == nil {
			emitFail(ctx, w, idp, identity, "identity_conflict", nil)
			return ResolveOutcome{}, authn.ErrFederationIdentityConflict(idp.Slug, idp.DisplayName)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return ResolveOutcome{}, fmt.Errorf("federation: authoritative identity lookup: %w", err)
		}

		// Lock the unconsumed, unexpired invite; any "gone" branch collapses
		// onto the same invite_required the consume path reports.
		enr, err := qtx.LockInviteEnrollmentForUpdate(ctx, enrollmentToken)
		if errors.Is(err, pgx.ErrNoRows) {
			emitFail(ctx, w, idp, identity, "invite_consumed_or_expired", nil)
			return ResolveOutcome{}, authn.ErrInviteRequired()
		}
		if err != nil {
			return ResolveOutcome{}, fmt.Errorf("federation: lock invite enrollment: %w", err)
		}

		// Same binding re-check as applyInviteProvision: catches admin slug
		// edits mid-flight and malformed flow state.
		if bound := boundInviteSlug(enr); bound != "" && bound != idp.Slug {
			emitFail(ctx, w, idp, identity, "invite_slug_mismatch", map[string]any{
				"enrollment_expected_slug": bound,
			})
			return ResolveOutcome{}, authn.ErrFederationInviteProviderMismatch(idp.Slug, idp.DisplayName)
		}

		avatarURL := pgtype.Text{}
		if identity.AvatarURL != "" {
			avatarURL = pgtype.Text{String: identity.AvatarURL, Valid: true}
		}
		if _, err := qtx.AttachInviteIdentity(ctx, db.AttachInviteIdentityParams{
			Token:                    enrollmentToken,
			FederatedUpstreamIdpID:   pgtype.Int8{Int64: idp.ID, Valid: true},
			FederatedUpstreamIdpSlug: pgtype.Text{String: idp.Slug, Valid: true},
			FederatedUpstreamIss:     pgtype.Text{String: identity.Issuer, Valid: true},
			FederatedUpstreamSub:     pgtype.Text{String: identity.Subject, Valid: true},
			FederatedDisplayName:     pgtype.Text{String: identity.DisplayName, Valid: true},
			FederatedUpstreamData:    upstreamData,
			FederatedAvatarUrl:       avatarURL,
			FederatedBrowserDigest:   pgtype.Text{String: browserDigest, Valid: true},
		}); err != nil {
			return ResolveOutcome{}, fmt.Errorf("federation: attach invite identity: %w", err)
		}

		reason := "provider"
		if enr.RequireLocalCredential {
			reason = "invite"
		}
		audit.RecordOrLog(ctx, txAudit, audit.Record{
			Factor: audit.FactorEnrollment,
			Event:  audit.EventIdentityVerified,
			Detail: map[string]any{
				"idp_slug":             idp.Slug,
				"upstream_iss":         identity.Issuer,
				"upstream_sub":         identity.Subject,
				"require_local_reason": reason,
			},
		})

		grant := &EnrollmentGrant{
			Token:     enrollmentToken,
			Intent:    "invite",
			ExpiresAt: enr.ExpiresAt.Time,
		}
		return ResolveOutcome{Enrollment: grant}, nil
	})
}

// runProvisionTx is the transactional wrapper shared by applyInviteProvision
// and applyAutoProvision (originally runInviteTx — both apply paths now
// reuse the same wrapper because the shape is identical: collision
// check + InsertAccount + InsertAccountIdentity + audit, all atomic).
// When pool is nil (tests), it just calls fn against the passed querier
// + the outer Writer — no transactional semantics, but the call order
// is preserved for assertion. When pool is non-nil (production), it
// opens a real pgxpool transaction, wraps it as a *db.Queries,
// constructs a tx-scoped audit.Writer that emits via the same tx, and
// commits only if fn returns nil. The tx-scoped audit writer is the
// load-bearing invariant — without it the credential_event FK to
// account.id races the uncommitted InsertAccount on a separate
// connection and silently fails (the audit Writer swallows errors by
// convention). See applyInviteProvision's audit-write site for the rationale.
func runProvisionTx(
	ctx context.Context,
	pool *pgxpool.Pool,
	q ModesQueries,
	w audit.Writer,
	fn func(qtx ModesQueries, txAudit audit.Writer, tx pgx.Tx) (ResolveOutcome, error),
) (ResolveOutcome, error) {
	if pool == nil {
		return fn(q, w, nil)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return ResolveOutcome{}, fmt.Errorf("federation/oidc: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // safe after Commit — pgx returns ErrTxClosed which we ignore.

	qtx := db.New(tx)
	txAudit := audit.NewWriter(qtx)
	outcome, err := fn(qtx, txAudit, tx)
	if err != nil {
		return ResolveOutcome{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ResolveOutcome{}, fmt.Errorf("federation/oidc: commit tx: %w", err)
	}
	return outcome, nil
}

// applyNoProvision rejects unknown identities for modes that never create
// accounts through the login entrypoint (invite_only, link_only). The
// existing-identity check happens before this, so reaching this function
// already implies "no account_identity row" — the only remaining branch is
// reject. The audit reason and the public error code are per-mode so the
// error page points the user at the right next step.
func applyNoProvision(
	ctx context.Context,
	w audit.Writer,
	idp *resolverProvider,
	identity *VerifiedIdentity,
) (ResolveOutcome, error) {
	if idp.Mode == ModeInviteOnly {
		emitFail(ctx, w, idp, identity, "no_account_invite_only", nil)
		return ResolveOutcome{}, authn.ErrInviteRequired()
	}
	emitFail(ctx, w, idp, identity, "link_required", nil)
	return ResolveOutcome{}, authn.ErrLinkRequired()
}

// syncClaims verifies that the identity's owning account is enabled, then
// transactionally refreshes local claims and the adapter-approved identity
// metadata. Any write failure rejects authentication so verified data cannot
// be partially refreshed.
func syncClaims(
	ctx context.Context,
	q ModesQueries,
	w audit.Writer,
	tx pgx.Tx,
	idp *resolverProvider,
	stored *db.AccountIdentity,
	identity *VerifiedIdentity,
	upstreamData []byte,
) error {
	displayName := identity.DisplayName
	email := identityEmail(identity)
	newEmail := pgtype.Text{String: email, Valid: email != ""}

	acct, err := q.GetAccountByID(ctx, stored.AccountID)
	if err != nil {
		return fmt.Errorf("federation: lookup resolved account: %w", err)
	}
	if acct.Disabled {
		return authn.ErrBadCredentials()
	}
	if displayName != "" && acct.DisplayName != displayName {
		if err := q.UpdateAccountDisplayName(ctx, db.UpdateAccountDisplayNameParams{
			ID:          stored.AccountID,
			DisplayName: displayName,
		}); err != nil {
			return fmt.Errorf("federation: update account display name: %w", err)
		}
	}
	// PHB-148: a verified upstream address is absorbed into account_email
	// (new row, or an unverified row flipped, never demoting a verified
	// one); an unverified upstream email only lands on the identity row
	// below. Nothing ever removes or downgrades existing addresses, so a
	// Steam login without an email claim no longer clears anything.
	//
	// The provider vouches only for addresses on its allowed domains: an
	// existing identity still signs in when its address drifts outside them,
	// but that address is not taken as verified.
	switch {
	case email == "" || !identity.EmailVerified:
	case len(idp.AllowedDomains) > 0 && !domainAllowed(email, idp.AllowedDomains):
		audit.RecordOrLog(ctx, w, audit.Record{
			AccountID: &stored.AccountID,
			Factor:    audit.FactorEmail,
			Event:     audit.EventFail,
			Detail: map[string]any{
				"address": email, "reason": "domain_not_allowed", "idp_slug": idp.Slug,
			},
		})
	default:
		absorbUpstream(ctx, q, tx, w, idp, identity, stored.AccountID, email)
	}
	if err := q.UpdateAccountIdentityVerifiedData(ctx, db.UpdateAccountIdentityVerifiedDataParams{
		ID:            stored.ID,
		UpstreamEmail: newEmail,
		UpstreamData:  upstreamData,
	}); err != nil {
		return fmt.Errorf("federation: update account identity data: %w", err)
	}
	return nil
}

// absorbInSavepoint runs the upstream absorption inside a savepoint so a
// losing race on the verified-address unique index cannot poison the sign-in
// transaction: the savepoint rolls back to just the failed statement. With
// no transaction (tests, pool-less callers) it runs bare.
func absorbInSavepoint(ctx context.Context, q email.Queries, tx pgx.Tx, accountID int32, address string, idpID int64) (email.AbsorbOutcome, db.AccountEmail, error) {
	if tx == nil {
		return email.AbsorbUpstream(ctx, q, accountID, address, idpID)
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return email.AbsorbSkipInvalid, db.AccountEmail{}, fmt.Errorf("federation: absorb savepoint: %w", err)
	}
	defer sp.Rollback(ctx) //nolint:errcheck // no-op after a clean inner commit
	outcome, row, err := email.AbsorbUpstream(ctx, q, accountID, address, idpID)
	if err != nil {
		return outcome, row, err // rollback releases the savepoint
	}
	if err := sp.Commit(ctx); err != nil {
		return outcome, row, fmt.Errorf("federation: absorb savepoint commit: %w", err)
	}
	return outcome, row, nil
}

// absorbUpstream folds a verified upstream address into the account's
// address list and audits the outcome (failures included). It never blocks
// the sign-in: a taken address or a full list is a skip, not an error.
func absorbUpstream(ctx context.Context, q ModesQueries, tx pgx.Tx, w audit.Writer, idp *resolverProvider, identity *VerifiedIdentity, accountID int32, address string) {
	outcome, _, err := absorbInSavepoint(ctx, q, tx, accountID, address, idp.ID)
	if err != nil {
		audit.RecordOrLog(ctx, w, audit.Record{
			AccountID: &accountID,
			Factor:    audit.FactorEmail,
			Event:     audit.EventFail,
			Detail: map[string]any{
				"address": address, "reason": "absorb_error",
				"idp_slug": idp.Slug, "error": err.Error(),
			},
		})
		return
	}
	switch outcome {
	case email.AbsorbAdded, email.AbsorbVerified:
		detail := map[string]any{"address": address, "via": "upstream", "idp_slug": idp.Slug}
		audit.RecordOrLog(ctx, w, audit.Record{
			AccountID: &accountID, Factor: audit.FactorEmail, Event: audit.EventVerified,
			CredentialRef: nil, Detail: detail,
		})
	case email.AbsorbSkipTaken, email.AbsorbSkipFull, email.AbsorbSkipInvalid:
		audit.RecordOrLog(ctx, w, audit.Record{
			AccountID: &accountID,
			Factor:    audit.FactorEmail,
			Event:     audit.EventFail,
			Detail: map[string]any{
				"address": address, "reason": string(outcome), "idp_slug": idp.Slug,
			},
		})
	}
}

type ResolveContext struct {
	Intent          Intent
	EnrollmentToken string
	LocalUsername   string
	LinkAccountID   *int32
	// RequireLocalUsername marks a prepared local adapter action. When true,
	// auto-provisioning must not silently fall back to an upstream username if
	// the identity became unknown after its prepare-time lookup.
	RequireLocalUsername bool
	// AccountLimitReached marks a browser already at its signed-in account
	// cap: an identity that would create a new account is refused with
	// account_limit_reached before anything is written.
	AccountLimitReached bool
	// BrowserDigest is the flow's browser binding. A verify-then-create
	// invite records it with the identity snapshot, so only the browser that
	// verified the identity can claim it.
	BrowserDigest string
}

type IdentityResolver interface {
	ResolveIdentity(context.Context, Provider, VerifiedIdentity, ResolveContext) (ResolveOutcome, error)
}

type Resolver struct {
	queries ModesQueries
	audit   audit.Writer
	pool    *pgxpool.Pool
}

func NewResolver(queries ModesQueries, writer audit.Writer, pool *pgxpool.Pool) *Resolver {
	return &Resolver{queries: queries, audit: writer, pool: pool}
}

func (r *Resolver) ResolveIdentity(ctx context.Context, provider Provider, identity VerifiedIdentity, resolution ResolveContext) (ResolveOutcome, error) {
	if identity.Issuer == "" || identity.Subject == "" {
		return ResolveOutcome{}, errors.New("federation: verified identity missing issuer or subject")
	}
	upstreamData, err := ValidateUpstreamData(identity.UpstreamData)
	if err != nil {
		return ResolveOutcome{}, err
	}
	row, err := resolverProviderFromProvider(provider)
	if err != nil {
		return ResolveOutcome{}, err
	}
	identity.DisplayName = upstreamDisplayName(identity.DisplayName)
	switch resolution.Intent {
	case IntentLink:
		if resolution.LinkAccountID == nil || *resolution.LinkAccountID <= 0 {
			return ResolveOutcome{}, authn.ErrFederationStateInvalid()
		}
		return r.resolveLink(ctx, &row, &identity, *resolution.LinkAccountID, upstreamData)
	case IntentInvite:
		requireLocal := !provider.AllowSignIn
		// The invitation itself can demand a local credential even when the
		// provider allows sign-in; both triggers take the same path. A failed
		// read must fail closed: guessing "no requirement" would provision the
		// account with no local credential, exactly what the flag prevents.
		enr, err := r.queries.GetEnrollmentByToken(ctx, resolution.EnrollmentToken)
		if err != nil {
			return ResolveOutcome{}, fmt.Errorf("federation: read invite requirement: %w", err)
		}
		if enr.RequireLocalCredential {
			requireLocal = true
		}
		if requireLocal {
			return attachInviteIdentity(ctx, r.queries, r.audit, &row, &identity, resolution.EnrollmentToken, resolution.BrowserDigest, upstreamData, r.pool)
		}
		return applyInviteProvision(ctx, r.queries, r.audit, &row, &identity, resolution.EnrollmentToken, upstreamData, r.pool, resolution.AccountLimitReached)
	case IntentLogin:
		username := resolution.LocalUsername
		if username == "" && !resolution.RequireLocalUsername {
			username = identity.Username
		}
		switch row.Mode {
		case ModeAutoProvision:
			// applyAutoProvision performs the single authoritative identity
			// lookup inside the provisioning transaction. It handles both a
			// newly-known identity and an unknown identity without a preflight
			// query that can immediately go stale.
			return applyAutoProvision(ctx, r.queries, r.audit, &row, &identity, username, resolution.RequireLocalUsername, upstreamData, r.pool, resolution.AccountLimitReached)
		case ModeInviteOnly, ModeLinkOnly:
			return resolve(ctx, r.queries, r.audit, &row, &identity, username, upstreamData, r.pool)
		default:
			return ResolveOutcome{}, fmt.Errorf("federation: unknown provider mode %q", row.Mode)
		}
	default:
		return ResolveOutcome{}, authn.ErrFederationStateInvalid()
	}
}

func (r *Resolver) resolveLink(ctx context.Context, provider *resolverProvider, identity *VerifiedIdentity, accountID int32, upstreamData []byte) (ResolveOutcome, error) {
	email := identityEmail(identity)
	if (provider.RequireVerifiedEmail || len(provider.AllowedDomains) > 0) && identity.EmailVerificationSupported && !identity.EmailVerified {
		return ResolveOutcome{}, NewFailure(FailureEmailNotVerified, map[string]any{"upstream_iss": identity.Issuer})
	}
	if len(provider.AllowedDomains) > 0 && !domainAllowed(email, provider.AllowedDomains) {
		return ResolveOutcome{}, NewFailure(FailureDomainNotAllowed, nil)
	}

	outcome, err := runProvisionTx(ctx, r.pool, r.queries, r.audit, func(qtx ModesQueries, txAudit audit.Writer, tx pgx.Tx) (ResolveOutcome, error) {
		_, err := qtx.GetAccountIdentityByIssuerSub(ctx, db.GetAccountIdentityByIssuerSubParams{
			UpstreamIss: identity.Issuer,
			UpstreamSub: identity.Subject,
		})
		switch {
		case err == nil:
			return ResolveOutcome{}, NewFailure(FailureLinkConflict, map[string]any{
				"iss": identity.Issuer, "sub": identity.Subject,
			})
		case !errors.Is(err, pgx.ErrNoRows):
			return ResolveOutcome{}, NewFailure(FailureLinkInsert, map[string]any{
				"iss": identity.Issuer, "sub": identity.Subject,
			})
		}
		account, err := qtx.GetAccountByID(ctx, accountID)
		if err != nil || account.Disabled {
			return ResolveOutcome{}, NewFailure(FailureLinkInsert, map[string]any{
				"iss": identity.Issuer, "sub": identity.Subject,
			})
		}
		linked, err := qtx.InsertAccountIdentity(ctx, db.InsertAccountIdentityParams{
			AccountID: accountID, UpstreamIdpID: provider.ID,
			UpstreamIss: identity.Issuer, UpstreamSub: identity.Subject,
			UpstreamEmail: pgtype.Text{String: email, Valid: email != ""},
			UpstreamData:  upstreamData,
		})
		if err != nil {
			reason := FailureLinkInsert
			if isUniqueViolation(err) {
				reason = FailureLinkConflict
			}
			return ResolveOutcome{}, NewFailure(reason, map[string]any{
				"iss": identity.Issuer, "sub": identity.Subject,
			})
		}
		// PHB-148: an explicit link absorbs a verified upstream address too,
		// audited through the transaction (same FK reason as provisioning).
		if email != "" && identity.EmailVerified {
			absorbUpstream(ctx, qtx, tx, txAudit, provider, identity, accountID, email)
		}
		return ResolveOutcome{
			AccountID: accountID, IdentityID: linked.ID, ProviderID: provider.ID,
			AMR: append([]string(nil), identity.AMR...),
		}, nil
	})
	if err != nil {
		return ResolveOutcome{}, err
	}

	// Match the original explicit-link sequence: the identity insert commits
	// before confirmation is attempted. Confirmation is best-effort because a
	// failed confirm leaves a valid pending link that can be confirmed at the
	// welcome gate on a later federated login.
	if err := r.queries.ConfirmAccountIdentity(ctx, outcome.IdentityID); err != nil {
		slog.WarnContext(ctx, "federation: confirm linked identity failed (will re-confirm at /welcome on next login)",
			"account_id", accountID, "err", err)
	} else {
		outcome.Confirmed = true
	}

	audit.RecordOrLog(ctx, r.audit, audit.Record{
		AccountID: new(accountID), Factor: audit.FactorFederationOIDC, Event: audit.EventLink,
		Detail: map[string]any{"idp_slug": provider.Slug, "upstream_iss": identity.Issuer, "upstream_sub": identity.Subject},
	})
	return outcome, nil
}

// domainAllowed splits on the last @, lowercases the domain part, and
// checks membership in allowed (case-insensitive). Empty email returns
// false — callers should not call this with an empty email.
func domainAllowed(email string, allowed []string) bool {
	at := strings.LastIndex(email, "@")
	if at < 0 || at == len(email)-1 {
		return false
	}
	dom := strings.ToLower(email[at+1:])
	for _, a := range allowed {
		if strings.ToLower(a) == dom {
			return true
		}
	}
	return false
}

// emitFail emits a single EventFail audit row with a structured reason
// code. No AccountID — at the point of failure there is no local
// account context yet (or the failure is pre-provision).
func emitFail(
	ctx context.Context,
	w audit.Writer,
	idp *resolverProvider,
	identity *VerifiedIdentity,
	reason string,
	extra map[string]any,
) {
	detail := map[string]any{
		"idp_slug": idp.Slug,
		"iss":      identity.Issuer,
		"sub":      identity.Subject,
		"mode":     idp.Mode,
		"reason":   reason,
	}
	for k, v := range extra {
		detail[k] = v
	}
	audit.RecordOrLog(ctx, w, audit.Record{
		Factor: audit.FactorFederationOIDC,
		Event:  audit.EventFail,
		Detail: detail,
	})
}

func useAuditDetail(idp *resolverProvider, identity *VerifiedIdentity) map[string]any {
	detail := map[string]any{
		"idp_slug": idp.Slug,
		"iss":      identity.Issuer,
		"sub":      identity.Subject,
	}
	if identity.UserInfoFallback {
		detail["fallback"] = "userinfo"
	}
	return detail
}

// ValidateUpstreamData enforces the storage boundary for adapter-approved
// identity metadata and returns the compact JSON object persisted to jsonb.
func ValidateUpstreamData(data map[string]string) ([]byte, error) {
	if len(data) > 16 {
		return nil, errors.New("federation: upstream identity data has too many keys")
	}
	for key, value := range data {
		if len(key) > 128 {
			return nil, errors.New("federation: upstream identity data key is too long")
		}
		if len(value) > 1024 {
			return nil, errors.New("federation: upstream identity data value is too long")
		}
	}
	indented, err := json.MarshalIndent(data, "", " ")
	if err != nil {
		return nil, fmt.Errorf("federation: encode upstream identity data: %w", err)
	}
	if len(indented) > 4096 {
		return nil, errors.New("federation: upstream identity data is too large")
	}
	if data == nil {
		return []byte(`{}`), nil
	}
	compact, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("federation: encode upstream identity data: %w", err)
	}
	return compact, nil
}

func identityEmail(identity *VerifiedIdentity) string {
	if identity == nil || identity.Email == nil {
		return ""
	}
	return *identity.Email
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
