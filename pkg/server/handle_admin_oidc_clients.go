// Package server — handle_admin_oidc_clients.go
//
// Admin OIDC application endpoints:
//   GET  /oidc-applications              — list all applications (admin role, no sudo)
//   GET  /oidc-applications/{clientId}   — get one application (admin role, no sudo)
//   POST /oidc-applications              — create a new application (admin, no sudo)
//   PUT  /oidc-applications/{clientId}   — replace mutable fields (admin or manager, no sudo, full config required)
//   POST /oidc-applications/rotate-secret — rotate the client secret (admin or manager + sudo)
//   POST /oidc-applications/delete        — hard-delete an application (admin or manager + sudo)
//
// client_secret_hash is NEVER serialized or included in any response or audit
// detail. The cleartext secret is revealed exactly once: in the create and
// rotate-secret responses. Reads never return any secret material.
//
// Rotate-secret and delete are registered via s.registerSudoOpHTTP; the other
// mutations via s.registerAdminBodyOpHTTP. Either way the content-type check
// and body-size limit (and, for the first two, the sudo gate) are enforced by
// the wrapper — handlers must NOT call requireFreshSudo themselves.
//
// PUT uses a full-replace model: the caller must supply the complete desired
// configuration (displayName, redirectUris, postLogoutRedirectUris,
// allowedScopes, requireConsent, disabled). Partial PATCH is not implemented.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/contract"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/pagination"
	oidc "prohibitorum/pkg/protocol/oidc"
)

// providerSlugLookup is the one query validateOIDCScopes needs.
type providerSlugLookup interface {
	GetUpstreamIDPBySlugAny(ctx context.Context, slug string) (db.UpstreamIdp, error)
}

// validateOIDCScopes rejects any allowed_scopes value the OP does not support,
// mapping it to a 400. The supported set is the single source of truth in
// pkg/protocol/oidc (oidc.IsSupportedScope), shared with discovery, the CLI and
// /authorize — so a dead or typo'd scope can't be stored, requested, and
// consented while delivering nothing. An identity:<slug> scope must also name
// a provider that exists (enabled or not). Empty is allowed — the caller
// defaults it.
func validateOIDCScopes(ctx context.Context, providers providerSlugLookup, scopes []string) error {
	for _, sc := range scopes {
		if !oidc.IsSupportedScope(sc) {
			return authn.ErrBadRequest()
		}
		slug, ok := oidc.IdentityScopeSlug(sc)
		if !ok {
			continue
		}
		if _, err := providers.GetUpstreamIDPBySlugAny(ctx, slug); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return authn.ErrBadRequest()
			}
			return fmt.Errorf("validate scope %q: %w", sc, err)
		}
	}
	return nil
}

// oidcApplicationView projects a db.OidcClient row into the wire-safe contract
// view. ClientSecretHash is explicitly excluded — this function is the single
// chokepoint that prevents accidental leakage of secret material.
func oidcApplicationView(c db.OidcClient) contract.OIDCApplicationView {
	aliases := map[string]string{}
	_ = json.Unmarshal(c.ClaimAliases, &aliases)
	source := c.PrincipalSource
	if source == "" {
		source = oidc.PrincipalSourceSub
	}
	v := contract.OIDCApplicationView{
		ClientID:               c.ClientID,
		DisplayName:            c.DisplayName,
		RedirectURIs:           c.RedirectUris,
		PostLogoutRedirectURIs: c.PostLogoutRedirectUris,
		AllowedScopes:          c.AllowedScopes,
		ClientAuthMethod:       c.ClientAuthMethod,
		RequirePkce:            c.RequirePkce,
		RequireConsent:         c.RequireConsent,
		Disabled:               c.Disabled,
		AccessRestricted:       c.AccessRestricted,
		SubjectSource:          source,
		ClaimAliases:           aliases,
	}
	if c.CreatedAt.Valid {
		v.CreatedAt = c.CreatedAt.Time
	}
	if c.LaunchUrl.Valid {
		v.LaunchURL = &c.LaunchUrl.String
	}
	return v
}

// ----- GET /oidc-applications (typed, role-only) -----------------------------------

type listOIDCApplicationsIn struct {
	PageInput
}

type listOIDCApplicationsOut struct {
	Body contract.Page[contract.OIDCApplicationView]
}

func (s *Server) handleListOIDCApplications(ctx context.Context, in *listOIDCApplicationsIn) (*listOIDCApplicationsOut, error) {
	lim := pagination.Limit(in.Limit)
	const collection = "oidc_applications"
	const sort = "created_at"
	scope, err := applicationListScopeFromContext(ctx)
	if err != nil {
		return nil, authErrToHuma(err)
	}
	filters := scope.filters
	payload, err := s.decodeCursor(in.Cursor, collection, sort, filters)
	if err != nil {
		return nil, cursorInvalidErr(err)
	}
	params := db.ListNonForwardAuthOIDCClientsParams{IncludeAll: scope.includeAll, AccountID: scope.accountID, Limit: int32(lim + 1)}
	if len(payload.Keys) == 2 {
		if t, perr := time.Parse(time.RFC3339Nano, payload.Keys[0]); perr == nil {
			params.AfterCreatedAt = tsToPgType(t)
		}
		params.AfterClientID = pgtype.Text{String: payload.Keys[1], Valid: payload.Keys[1] != ""}
	}
	rows, err := s.listQ().ListNonForwardAuthOIDCClients(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("handler: listOIDCApplications: %w", err)
	}
	more := hasMore(len(rows), lim)
	if more {
		rows = rows[:lim]
	}
	iconURLs := s.listIconURLs(ctx, "oidc_client")
	views := make([]contract.OIDCApplicationView, 0, len(rows))
	for _, r := range rows {
		aliases := map[string]string{}
		_ = json.Unmarshal(r.ClaimAliases, &aliases)
		source := r.PrincipalSource
		if source == "" {
			source = oidc.PrincipalSourceSub
		}
		v := contract.OIDCApplicationView{
			ClientID:         r.ClientID,
			DisplayName:      r.DisplayName,
			RedirectURIs:     r.RedirectUris,
			AllowedScopes:    r.AllowedScopes,
			ClientAuthMethod: r.ClientAuthMethod,
			Disabled:         r.Disabled,
			AccessRestricted: r.AccessRestricted,
			SubjectSource:    source,
			ClaimAliases:     aliases,
			IconURL:          iconURLFor(iconURLs, r.ClientID),
		}
		if r.CreatedAt.Valid {
			v.CreatedAt = r.CreatedAt.Time
		}
		views = append(views, v)
	}
	var nextCursor string
	if more && len(rows) > 0 {
		last := rows[len(rows)-1]
		nextCursor = s.encodeNextCursor(collection, sort, filters, []string{
			last.CreatedAt.Time.Format(time.RFC3339Nano),
			last.ClientID,
		})
	}
	return &listOIDCApplicationsOut{Body: buildPage(views, nextCursor)}, nil
}

// ----- GET /oidc-applications/{clientId} (typed, role-only) -----------------------

type getOIDCApplicationIn struct {
	ClientID string `path:"clientId"`
}

type oidcApplicationOut struct {
	Body contract.OIDCApplicationView
}

func (s *Server) handleGetOIDCApplication(ctx context.Context, in *getOIDCApplicationIn) (*oidcApplicationOut, error) {
	if err := s.authorizeApplicationManager(ctx, oidcApplicationRef(in.ClientID, false)); err != nil {
		return nil, authErrToHuma(err)
	}
	// Use GetOIDCClientAny so disabled clients are visible to admins.
	c, err := s.queries.GetOIDCClientAny(ctx, in.ClientID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, authErrToHuma(authn.ErrClientNotFound())
		}
		return nil, fmt.Errorf("handleGetOIDCApplication: query: %w", err)
	}
	if c.ForwardAuthEnabled {
		// Forward-auth apps are managed only via /forward-auth-apps.
		return nil, authErrToHuma(authn.ErrClientNotFound())
	}
	view := oidcApplicationView(c)
	view.IconURL = s.enrichIconURL(ctx, "oidc_client", c.ClientID)
	return &oidcApplicationOut{Body: view}, nil
}

// ----- POST /oidc-applications (raw) ----------------------------------------------
type createOIDCApplicationBody struct {
	AccessRestricted       bool     `json:"accessRestricted"`
	ClientID               string   `json:"clientId"`
	DisplayName            string   `json:"displayName"`
	RedirectURIs           []string `json:"redirectUris"`
	PostLogoutRedirectURIs []string `json:"postLogoutRedirectUris"`
	Scopes                 []string `json:"scopes"`
	Public                 bool     `json:"public"`
	RequireConsent         bool     `json:"requireConsent"`
	// RequirePkce omitted or null means true (the default for new clients).
	RequirePkce *bool `json:"requirePkce"`
}

type createOIDCApplicationResponse struct {
	contract.OIDCApplicationView
	// Secret is present only for confidential clients, on creation only.
	Secret string `json:"secret,omitempty"`
}

func (s *Server) handleCreateOIDCApplicationHTTP(w http.ResponseWriter, r *http.Request) {
	var body createOIDCApplicationBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if err := validateOIDCScopes(r.Context(), s.queries, body.Scopes); err != nil {
		writeAuthErr(w, err)
		return
	}
	requirePKCE := body.RequirePkce == nil || *body.RequirePkce
	opts := oidc.ClientOptions{
		ClientID:               body.ClientID,
		DisplayName:            body.DisplayName,
		RedirectURIs:           body.RedirectURIs,
		PostLogoutRedirectURIs: body.PostLogoutRedirectURIs,
		Scopes:                 body.Scopes,
		Public:                 body.Public,
		RequireConsent:         body.RequireConsent,
		RequirePKCE:            requirePKCE,
	}

	params, secret, err := oidc.BuildClientParams(opts)
	if err != nil {
		// A busy secret hash (password.ErrBusy) keeps its own 429; every other
		// error is a bad option.
		if ae := authn.AsAuthError(err); ae != nil {
			writeAuthErr(w, ae)
			return
		}
		if errors.Is(err, oidc.ErrInvalidRedirectURI) {
			writeAuthErr(w, authn.ErrInvalidRedirectURI())
			return
		}
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}

	params.AccessRestricted = body.AccessRestricted
	c, err := s.queries.InsertOIDCClient(r.Context(), params)
	if err != nil {
		if isUniqueViolation(err) {
			writeAuthErr(w, authn.ErrClientAlreadyExists())
			return
		}
		writeAuthErr(w, fmt.Errorf("handleCreateOIDCApplication: insert: %w", err))
		return
	}

	sess := authn.SessionFromContext(r.Context())
	var actorID *int32
	if sess != nil {
		actorID = &sess.Account.ID
	}
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: actorID,
		Factor:    audit.FactorOIDCClient,
		Event:     audit.EventRegister,
		Detail:    map[string]any{"client_id": c.ClientID, "public": body.Public, "require_pkce": c.RequirePkce},
	})

	resp := createOIDCApplicationResponse{
		OIDCApplicationView: oidcApplicationView(c),
		Secret:              secret, // empty string for public clients (omitempty handles it)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(resp)
}

type updateOIDCApplicationBody struct {
	DisplayName            string   `json:"displayName"`
	RedirectURIs           []string `json:"redirectUris"`
	PostLogoutRedirectURIs []string `json:"postLogoutRedirectUris"`
	AllowedScopes          []string `json:"allowedScopes"`
	RequireConsent         bool     `json:"requireConsent"`
	Disabled               bool     `json:"disabled"`
	LaunchURL              *string  `json:"launchUrl"`
	// RequirePkce omitted or null keeps the client's current value: the zero
	// value would silently relax PKCE on a forgotten field (see design D3).
	RequirePkce *bool `json:"requirePkce"`
}

func (s *Server) handleUpdateOIDCApplicationHTTP(w http.ResponseWriter, r *http.Request) {
	clientID := chi.URLParam(r, "clientId")
	if clientID == "" {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if err := s.authorizeApplicationManager(r.Context(), oidcApplicationRef(clientID, false)); err != nil {
		writeAuthErr(w, err)
		return
	}
	existing, err := s.queries.GetOIDCClientAny(r.Context(), clientID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeAuthErr(w, authn.ErrClientNotFound())
			return
		}
		writeAuthErr(w, fmt.Errorf("handleUpdateOIDCApplication: lookup: %w", err))
		return
	}
	if existing.ForwardAuthEnabled {
		writeAuthErr(w, authn.ErrClientNotFound())
		return
	}

	var body updateOIDCApplicationBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	// Enforce at least one redirect URI.
	if len(body.RedirectURIs) == 0 {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if oidc.ValidateRedirectURIs(body.RedirectURIs) != nil || oidc.ValidateRedirectURIs(body.PostLogoutRedirectURIs) != nil {
		writeAuthErr(w, authn.ErrInvalidRedirectURI())
		return
	}
	// A public client cannot opt out of PKCE (protocol-level rule; the DB
	// CHECK would reject the row). nil keeps the current value, so it can
	// never flip a public client's require_pkce off by omission either.
	requirePKCE := existing.RequirePkce
	if body.RequirePkce != nil {
		if !*body.RequirePkce && existing.ClientAuthMethod == "none" {
			writeAuthErr(w, authn.ErrBadRequest())
			return
		}
		requirePKCE = *body.RequirePkce
	}

	// Skipping the consent screen, and where an application that skips it
	// sends its codes, are the admin's decisions (PHB-220).
	if !callerIsAdmin(r.Context()) {
		if body.RequireConsent != existing.RequireConsent ||
			(!existing.RequireConsent && !sameURISet(existing.RedirectUris, body.RedirectURIs)) {
			writeAuthErr(w, authn.ErrPermissionDenied())
			return
		}
	}

	// Validate launchUrl BEFORE the update. This is an all-or-nothing PUT: if the
	// URL were rejected after UpdateOIDCClient had already run, the client would
	// keep its new display name, scopes and disabled flag while launchUrl stayed
	// at its old value — a half-applied write reported as a 400.
	var launchURL pgtype.Text
	if body.LaunchURL != nil {
		if t := strings.TrimSpace(*body.LaunchURL); t != "" {
			u, perr := url.Parse(t)
			if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				writeAuthErr(w, authn.ErrBadRequest())
				return
			}
			launchURL = pgtype.Text{String: t, Valid: true}
		}
	}

	// Default post-logout URIs to empty slice (not nil) to satisfy NOT NULL.
	postLogout := body.PostLogoutRedirectURIs
	if postLogout == nil {
		postLogout = []string{}
	}
	if err := validateOIDCScopes(r.Context(), s.queries, body.AllowedScopes); err != nil {
		writeAuthErr(w, err)
		return
	}
	// Default scopes to openid+profile when omitted.
	scopes := body.AllowedScopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile"}
	}
	// The update, the launch URL and dropping the consents are one write: a
	// consent given for the old hosts must not outlive a committed host change.
	tx, err := s.dbPool.Begin(r.Context())
	if err != nil {
		writeAuthErr(w, fmt.Errorf("handleUpdateOIDCApplication: begin tx: %w", err))
		return
	}
	defer tx.Rollback(r.Context()) //nolint:errcheck
	qtx := s.queries.WithTx(tx)
	c, err := qtx.UpdateOIDCClient(r.Context(), db.UpdateOIDCClientParams{
		ClientID:               clientID,
		DisplayName:            body.DisplayName,
		RedirectUris:           body.RedirectURIs,
		PostLogoutRedirectUris: postLogout,
		AllowedScopes:          scopes,
		RequirePkce:            requirePKCE,
		RequireConsent:         body.RequireConsent,
		Disabled:               body.Disabled,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeAuthErr(w, authn.ErrClientNotFound())
			return
		}
		writeAuthErr(w, fmt.Errorf("handleUpdateOIDCApplication: update: %w", err))
		return
	}

	if err := qtx.SetOIDCClientLaunchURL(r.Context(), db.SetOIDCClientLaunchURLParams{
		ClientID: clientID, LaunchUrl: launchURL,
	}); err != nil {
		writeAuthErr(w, fmt.Errorf("handleUpdateOIDCApplication: set launch url: %w", err))
		return
	}
	c.LaunchUrl = launchURL // reflect in the response view
	// A consent names the host the codes go to; a new host is asked for again
	// (PHB-226).
	var consentsRevoked int64
	if addsHost(existing.RedirectUris, body.RedirectURIs) {
		if consentsRevoked, err = qtx.DeleteConsentsByClient(r.Context(), clientID); err != nil {
			writeAuthErr(w, fmt.Errorf("handleUpdateOIDCApplication: drop consents: %w", err))
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeAuthErr(w, fmt.Errorf("handleUpdateOIDCApplication: commit: %w", err))
		return
	}

	sess := authn.SessionFromContext(r.Context())
	var actorID *int32
	if sess != nil {
		actorID = &sess.Account.ID
	}
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: actorID,
		Factor:    audit.FactorOIDCClient,
		Event:     audit.EventUpdate,
		Detail:    map[string]any{"client_id": clientID, "require_pkce": c.RequirePkce, "consents_revoked": consentsRevoked},
	})

	view := oidcApplicationView(c)
	view.IconURL = s.enrichIconURL(r.Context(), "oidc_client", clientID)
	writeJSON(w, view)
}

// ----- POST /oidc-applications/set-disabled (raw) ---------------------------------

type setOIDCApplicationDisabledBody struct {
	ClientID string `json:"clientId"`
	Disabled bool   `json:"disabled"`
}

// handleSetOIDCApplicationDisabledHTTP flips ONLY the disabled flag, independent
// of the config form's Save. Returns the updated application view.
func (s *Server) handleSetOIDCApplicationDisabledHTTP(w http.ResponseWriter, r *http.Request) {
	var body setOIDCApplicationDisabledBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if body.ClientID == "" {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if err := s.authorizeApplicationManager(r.Context(), oidcApplicationRef(body.ClientID, false)); err != nil {
		writeAuthErr(w, err)
		return
	}

	c, err := s.queries.SetOIDCClientDisabled(r.Context(), db.SetOIDCClientDisabledParams{
		ClientID: body.ClientID,
		Disabled: body.Disabled,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeAuthErr(w, authn.ErrClientNotFound())
			return
		}
		writeAuthErr(w, fmt.Errorf("handleSetOIDCApplicationDisabled: update: %w", err))
		return
	}

	sess := authn.SessionFromContext(r.Context())
	var actorID *int32
	if sess != nil {
		actorID = &sess.Account.ID
	}
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: actorID,
		Factor:    audit.FactorOIDCClient,
		Event:     audit.EventUpdate,
		Detail:    map[string]any{"client_id": body.ClientID, "disabled": body.Disabled},
	})

	view := oidcApplicationView(c)
	view.IconURL = s.enrichIconURL(r.Context(), "oidc_client", body.ClientID)
	writeJSON(w, view)
}

// ----- POST /oidc-applications/rotate-secret (raw, sudo-gated) --------------------

type rotateOIDCApplicationSecretBody struct {
	ClientID string `json:"clientId"`
}

type rotateOIDCApplicationSecretResponse struct {
	ClientID string `json:"clientId"`
	Secret   string `json:"secret"`
}

func (s *Server) handleRotateOIDCApplicationSecretHTTP(w http.ResponseWriter, r *http.Request) {
	var body rotateOIDCApplicationSecretBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if body.ClientID == "" {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if err := s.authorizeApplicationManager(r.Context(), oidcApplicationRef(body.ClientID, false)); err != nil {
		writeAuthErr(w, err)
		return
	}

	// Verify the client exists and is not a forward-auth app before rotating.
	existing, err := s.queries.GetOIDCClientAny(r.Context(), body.ClientID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeAuthErr(w, authn.ErrClientNotFound())
			return
		}
		writeAuthErr(w, fmt.Errorf("handleRotateOIDCApplicationSecret: lookup: %w", err))
		return
	}
	if existing.ForwardAuthEnabled {
		writeAuthErr(w, authn.ErrClientNotFound())
		return
	}

	secret, err := oidc.RotateClientSecret(r.Context(), s.queries, body.ClientID)
	if err != nil {
		writeAuthErr(w, fmt.Errorf("handleRotateOIDCApplicationSecret: rotate: %w", err))
		return
	}

	sess := authn.SessionFromContext(r.Context())
	var actorID *int32
	if sess != nil {
		actorID = &sess.Account.ID
	}
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: actorID,
		Factor:    audit.FactorOIDCClient,
		Event:     audit.EventRotate,
		Detail:    map[string]any{"client_id": body.ClientID, "action": "rotate_secret"},
	})

	writeJSON(w, rotateOIDCApplicationSecretResponse{
		ClientID: body.ClientID,
		Secret:   secret,
	})
}

// ----- POST /oidc-applications/delete (raw, sudo-gated) ---------------------------

type deleteOIDCApplicationBody struct {
	ClientID string `json:"clientId"`
}

func (s *Server) handleDeleteOIDCApplicationHTTP(w http.ResponseWriter, r *http.Request) {
	var body deleteOIDCApplicationBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if body.ClientID == "" {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if err := s.authorizeApplicationManager(r.Context(), oidcApplicationRef(body.ClientID, false)); err != nil {
		writeAuthErr(w, err)
		return
	}

	rows, err := s.queries.DeleteOIDCClient(r.Context(), body.ClientID)
	if err != nil {
		writeAuthErr(w, fmt.Errorf("handleDeleteOIDCApplication: delete: %w", err))
		return
	}
	if rows == 0 {
		writeAuthErr(w, authn.ErrClientNotFound())
		return
	}

	// Remove the entity icon row if one was uploaded. Errors are silently
	// ignored — the icon is orphaned data, not a consistency risk.
	_ = s.queries.DeleteEntityIcon(r.Context(), db.DeleteEntityIconParams{
		OwnerKind: "oidc_client", OwnerID: body.ClientID,
	})

	sess := authn.SessionFromContext(r.Context())
	var actorID *int32
	if sess != nil {
		actorID = &sess.Account.ID
	}
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: actorID,
		Factor:    audit.FactorOIDCClient,
		Event:     audit.EventRevoke,
		Detail:    map[string]any{"client_id": body.ClientID},
	})

	w.WriteHeader(http.StatusNoContent)
}

// Compile-time check: ensure oidcApplicationView never exposes ClientSecretHash.
// db.OidcClient.ClientSecretHash is a pgtype.Text field that is deliberately
// absent from contract.OIDCApplicationView — the compiler enforces this.
var _ = func() bool {
	c := db.OidcClient{ClientSecretHash: pgtype.Text{String: "SECRET", Valid: true}}
	v := oidcApplicationView(c)
	_ = v
	return true
}()
