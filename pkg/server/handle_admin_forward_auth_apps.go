// Package server — handle_admin_forward_auth_apps.go
//
// Admin forward-auth application endpoints. A forward-auth app is an oidc_client
// with forward_auth_enabled=true; it is presented as its own section and
// excluded from the OIDC-applications list (see handle_admin_oidc_clients.go).
// Application policy management is available only through the managed
// application workspace, which binds every policy group to its app.
//
// Reads are typed (registerOp); mutations are raw. Delete is sudo-gated via
// registerSudoOpHTTP; create, update and set-disabled go through
// registerAdminBodyOpHTTP (no sudo), mirroring the OIDC routes. Handlers must
// NOT call requireFreshSudo themselves.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// forwardAuthAppView projects the common FA columns into the wire view. Shared
// by every FA row shape (list/get/update) since they select the same columns.
func forwardAuthAppView(clientID, displayName string, host pgtype.Text, accessRestricted, disabled bool, createdAt pgtype.Timestamptz, principalSource ...string) contract.ForwardAuthAppView {
	source := oidc.PrincipalSourceUsername
	if len(principalSource) > 0 && principalSource[0] != "" {
		source = principalSource[0]
	}
	v := contract.ForwardAuthAppView{
		ClientID:         clientID,
		DisplayName:      displayName,
		ForwardAuthHost:  host.String, // "" when !Valid
		AccessRestricted: accessRestricted,
		Disabled:         disabled,
		RemoteUserSource: source,
	}
	if createdAt.Valid {
		v.CreatedAt = createdAt.Time
	}
	return v
}

func faActorID(ctx context.Context) *int32 {
	if sess := authn.SessionFromContext(ctx); sess != nil {
		return &sess.Account.ID
	}
	return nil
}

// ----- GET /forward-auth-apps (typed, role-only) -----------------------------

type listForwardAuthAppsIn struct {
	PageInput
}

type listForwardAuthAppsOut struct {
	Body contract.Page[contract.ForwardAuthAppView]
}

func (s *Server) handleListForwardAuthApps(ctx context.Context, in *listForwardAuthAppsIn) (*listForwardAuthAppsOut, error) {
	lim := pagination.Limit(in.Limit)
	const collection = "forward_auth_apps"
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
	params := db.ListForwardAuthClientsParams{IncludeAll: scope.includeAll, AccountID: scope.accountID, Limit: int32(lim + 1)}
	if len(payload.Keys) == 2 {
		if t, perr := time.Parse(time.RFC3339Nano, payload.Keys[0]); perr == nil {
			params.AfterCreatedAt = tsToPgType(t)
		}
		params.AfterClientID = pgtype.Text{String: payload.Keys[1], Valid: payload.Keys[1] != ""}
	}
	rows, err := s.listQ().ListForwardAuthClients(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("handler: listForwardAuthApps: %w", err)
	}
	more := hasMore(len(rows), lim)
	if more {
		rows = rows[:lim]
	}
	iconURLs := s.listIconURLs(ctx, "oidc_client")
	views := make([]contract.ForwardAuthAppView, 0, len(rows))
	for _, r := range rows {
		view := forwardAuthAppView(r.ClientID, r.DisplayName, r.ForwardAuthHost, r.AccessRestricted, r.Disabled, r.CreatedAt, r.PrincipalSource)
		view.IconURL = iconURLFor(iconURLs, r.ClientID)
		views = append(views, view)
	}
	var nextCursor string
	if more && len(rows) > 0 {
		last := rows[len(rows)-1]
		nextCursor = s.encodeNextCursor(collection, sort, filters, []string{
			last.CreatedAt.Time.Format(time.RFC3339Nano),
			last.ClientID,
		})
	}
	return &listForwardAuthAppsOut{Body: buildPage(views, nextCursor)}, nil
}

// ----- GET /forward-auth-apps/{clientId} (typed, role-only) ------------------

type getForwardAuthAppIn struct {
	ClientID string `path:"clientId"`
}

type forwardAuthAppOut struct {
	Body contract.ForwardAuthAppView
}

func (s *Server) handleGetForwardAuthApp(ctx context.Context, in *getForwardAuthAppIn) (*forwardAuthAppOut, error) {
	if err := s.authorizeApplicationManager(ctx, oidcApplicationRef(in.ClientID, true)); err != nil {
		return nil, authErrToHuma(err)
	}
	r, err := s.queries.GetForwardAuthAppByID(ctx, in.ClientID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, authErrToHuma(authn.ErrClientNotFound())
		}
		return nil, fmt.Errorf("handleGetForwardAuthApp: %w", err)
	}
	view := forwardAuthAppView(r.ClientID, r.DisplayName, r.ForwardAuthHost, r.AccessRestricted, r.Disabled, r.CreatedAt, r.PrincipalSource)
	view.IconURL = s.enrichIconURL(ctx, "oidc_client", r.ClientID)
	return &forwardAuthAppOut{Body: view}, nil
}

// ----- POST /forward-auth-apps (raw) -----------------------------------------

// forwardAuthHostUniqueIndex keeps one forward-auth application per host
// (db/migrations/018_forward_auth.sql); hosts are stored canonical, so it also
// refuses another spelling of a taken name.
const forwardAuthHostUniqueIndex = "oidc_client_forward_auth_host_uq"

type createForwardAuthAppBody struct {
	AccessRestricted bool   `json:"accessRestricted"`
	ClientID         string `json:"clientId"`
	Host             string `json:"host"`
	DisplayName      string `json:"displayName"`
}

// decodeForwardAuthAppBody rejects unknown fields, so a client still sending
// the removed scopes vocabulary gets 400 instead of silent acceptance.
func decodeForwardAuthAppBody(r *http.Request, dst any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return authn.ErrBadRequest()
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return authn.ErrBadRequest()
	}
	return nil
}

func (s *Server) handleCreateForwardAuthAppHTTP(w http.ResponseWriter, r *http.Request) {
	var body createForwardAuthAppBody
	if err := decodeForwardAuthAppBody(r, &body); err != nil {
		writeAuthErr(w, err)
		return
	}
	if body.ClientID == "" || body.Host == "" {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	host, ok := oidc.CanonicalForwardAuthHost(body.Host)
	if !ok {
		writeAuthErr(w, authn.ErrInvalidForwardAuthHost())
		return
	}

	tx, err := s.dbPool.Begin(r.Context())
	if err != nil {
		writeAuthErr(w, fmt.Errorf("handleCreateForwardAuthApp: begin tx: %w", err))
		return
	}
	defer tx.Rollback(r.Context()) //nolint:errcheck
	qtx := s.queries.WithTx(tx)
	c, err := oidc.RegisterForwardAuthApp(r.Context(), qtx, body.ClientID, host, body.DisplayName)
	if err != nil {
		if uniqueViolationConstraint(err) == forwardAuthHostUniqueIndex {
			writeAuthErr(w, authn.ErrForwardAuthHostTaken())
			return
		}
		if isUniqueViolation(err) {
			writeAuthErr(w, authn.ErrClientAlreadyExists())
			return
		}
		writeAuthErr(w, fmt.Errorf("handleCreateForwardAuthApp: %w", err))
		return
	}

	// Publish the client, proxy config and access policy together.
	if _, err := qtx.SetOIDCClientAccessRestricted(r.Context(), db.SetOIDCClientAccessRestrictedParams{
		ClientID: body.ClientID, AccessRestricted: body.AccessRestricted,
	}); err != nil {
		writeAuthErr(w, fmt.Errorf("handleCreateForwardAuthApp: set access: %w", err))
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeAuthErr(w, fmt.Errorf("handleCreateForwardAuthApp: commit: %w", err))
		return
	}

	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: faActorID(r.Context()),
		Factor:    audit.FactorOIDCClient,
		Event:     audit.EventRegister,
		Detail:    map[string]any{"client_id": body.ClientID, "forward_auth": true, "host": host},
	})

	// c is the full OidcClient returned by InsertOIDCClient (before the FA
	// flag/host update is applied by RegisterForwardAuthApp's SetForwardAuthConfig
	// call). Build the view from the committed create-time values.
	view := forwardAuthAppView(c.ClientID, c.DisplayName, pgtype.Text{String: host, Valid: true}, body.AccessRestricted, c.Disabled, c.CreatedAt, oidc.PrincipalSourceUsername)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(view)
}

// ----- PUT /forward-auth-apps/{clientId} (raw) -------------------------------

type updateForwardAuthAppBody struct {
	DisplayName string `json:"displayName"`
	Host        string `json:"host"`
}

func (s *Server) handleUpdateForwardAuthAppHTTP(w http.ResponseWriter, r *http.Request) {
	clientID := chi.URLParam(r, "clientId")
	if clientID == "" {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	var body updateForwardAuthAppBody
	if err := decodeForwardAuthAppBody(r, &body); err != nil {
		writeAuthErr(w, err)
		return
	}
	if body.Host == "" {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	host, ok := oidc.CanonicalForwardAuthHost(body.Host)
	if !ok {
		writeAuthErr(w, authn.ErrInvalidForwardAuthHost())
		return
	}

	if err := s.authorizeApplicationManager(r.Context(), oidcApplicationRef(clientID, true)); err != nil {
		writeAuthErr(w, err)
		return
	}
	// A forward-auth app never shows a consent screen, so where it sends its
	// codes is the admin's decision (PHB-220).
	if !callerIsAdmin(r.Context()) {
		existing, err := s.queries.GetForwardAuthAppByID(r.Context(), clientID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeAuthErr(w, authn.ErrClientNotFound())
				return
			}
			writeAuthErr(w, fmt.Errorf("handleUpdateForwardAuthApp: lookup: %w", err))
			return
		}
		if existing.ForwardAuthHost.String != host {
			writeAuthErr(w, authn.ErrPermissionDenied())
			return
		}
	}

	row, err := s.queries.UpdateForwardAuthApp(r.Context(), db.UpdateForwardAuthAppParams{
		ClientID:        clientID,
		DisplayName:     body.DisplayName,
		RedirectUris:    []string{oidc.ForwardAuthCallbackURI(host)},
		ForwardAuthHost: pgtype.Text{String: host, Valid: true},
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeAuthErr(w, authn.ErrClientNotFound())
			return
		}
		if uniqueViolationConstraint(err) == forwardAuthHostUniqueIndex {
			writeAuthErr(w, authn.ErrForwardAuthHostTaken())
			return
		}
		if isUniqueViolation(err) {
			writeAuthErr(w, authn.ErrClientAlreadyExists())
			return
		}
		writeAuthErr(w, fmt.Errorf("handleUpdateForwardAuthApp: %w", err))
		return
	}

	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: faActorID(r.Context()),
		Factor:    audit.FactorOIDCClient,
		Event:     audit.EventUpdate,
		Detail:    map[string]any{"client_id": clientID, "forward_auth": true, "host": host},
	})

	view := forwardAuthAppView(row.ClientID, row.DisplayName, row.ForwardAuthHost, row.AccessRestricted, row.Disabled, row.CreatedAt, row.PrincipalSource)
	view.IconURL = s.enrichIconURL(r.Context(), "oidc_client", row.ClientID)
	writeJSON(w, view)
}

// ----- POST /forward-auth-apps/set-disabled (raw, admin-only, no sudo) -------

type setForwardAuthAppDisabledBody struct {
	ClientID string `json:"clientId"`
	Disabled bool   `json:"disabled"`
}

func (s *Server) handleSetForwardAuthAppDisabledHTTP(w http.ResponseWriter, r *http.Request) {
	var body setForwardAuthAppDisabledBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if body.ClientID == "" {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if err := s.authorizeApplicationManager(r.Context(), oidcApplicationRef(body.ClientID, true)); err != nil {
		writeAuthErr(w, err)
		return
	}
	// Guard: only operate on a forward-auth app.
	if _, err := s.queries.GetForwardAuthAppByID(r.Context(), body.ClientID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeAuthErr(w, authn.ErrClientNotFound())
			return
		}
		writeAuthErr(w, fmt.Errorf("handleSetForwardAuthAppDisabled: lookup: %w", err))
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
		writeAuthErr(w, fmt.Errorf("handleSetForwardAuthAppDisabled: update: %w", err))
		return
	}

	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: faActorID(r.Context()),
		Factor:    audit.FactorOIDCClient,
		Event:     audit.EventUpdate,
		Detail:    map[string]any{"client_id": body.ClientID, "forward_auth": true, "disabled": body.Disabled},
	})

	// SetOIDCClientDisabled returns a full OidcClient; project only FA fields.
	view := forwardAuthAppView(c.ClientID, c.DisplayName, c.ForwardAuthHost, c.AccessRestricted, c.Disabled, c.CreatedAt, c.PrincipalSource)
	view.IconURL = s.enrichIconURL(r.Context(), "oidc_client", c.ClientID)
	writeJSON(w, view)
}

// ----- POST /forward-auth-apps/delete (raw, sudo-gated) ----------------------

type deleteForwardAuthAppBody struct {
	ClientID string `json:"clientId"`
}

func (s *Server) handleDeleteForwardAuthAppHTTP(w http.ResponseWriter, r *http.Request) {
	var body deleteForwardAuthAppBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if body.ClientID == "" {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	if err := s.authorizeApplicationManager(r.Context(), oidcApplicationRef(body.ClientID, true)); err != nil {
		writeAuthErr(w, err)
		return
	}
	// Guard: ensure it's a forward-auth app before dropping the backing client.
	if _, err := s.queries.GetForwardAuthAppByID(r.Context(), body.ClientID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeAuthErr(w, authn.ErrClientNotFound())
			return
		}
		writeAuthErr(w, fmt.Errorf("handleDeleteForwardAuthApp: lookup: %w", err))
		return
	}

	rows, err := s.queries.DeleteOIDCClient(r.Context(), body.ClientID)
	if err != nil {
		writeAuthErr(w, fmt.Errorf("handleDeleteForwardAuthApp: delete: %w", err))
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

	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: faActorID(r.Context()),
		Factor:    audit.FactorOIDCClient,
		Event:     audit.EventRevoke,
		Detail:    map[string]any{"client_id": body.ClientID, "forward_auth": true},
	})

	w.WriteHeader(http.StatusNoContent)
}
