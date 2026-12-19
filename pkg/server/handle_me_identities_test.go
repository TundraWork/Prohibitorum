// Package server — handle_me_identities_test.go
//
// Handler-level tests for the /me/identities surface (Task 8). The list +
// unlink endpoints get a dedicated narrow fake (fakeIdentitiesQueries) so we
// can exercise the last-sign-in-method logic in isolation; the link/begin +
// link/callback endpoints reuse the federation harness from
// handle_federation_test.go since they share the federator's KV state model.

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/sirupsen/logrus"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/contract"
	"prohibitorum/pkg/db"
	fedoidc "prohibitorum/pkg/federation"
	federationoidc "prohibitorum/pkg/federation/providers/oidc"
	federationsteam "prohibitorum/pkg/federation/providers/steam"
	"prohibitorum/pkg/kv"
	sessstore "prohibitorum/pkg/session"
)

// --- fakeIdentitiesQueries -------------------------------------------------

// fakeIdentitiesQueries satisfies meIdentitiesQueries + authn.FlowQueries.
// Embeds db.Querier so any unexpected dispatch nil-panics — the loudest
// possible signal that the fake is missing a method the handler reached for.
type fakeIdentitiesQueries struct {
	db.Querier

	mu sync.Mutex

	webauthnRows []db.WebauthnCredential
	passwordRow  *db.PasswordCredential
	totpRow      *db.TotpCredential
	identityRows []db.ListAccountIdentitiesByAccountRow

	// usableIdentityIDs is the set of identity row IDs whose upstream IdP is
	// ENABLED (i.e., usable for sign-in). If an identity's ID is absent from
	// this set, CountUsableSignInFederation does not count it, mirroring the
	// production query that filters on upstream_idp.enabled=true. Use
	// seedUsableIdentity to plant an identity that is counted as usable, and
	// seedDisabledIdentity to plant one that is present but not counted.
	usableIdentityIDs map[int64]struct{}

	deletedIdentities []db.DeleteAccountIdentityParams
	events            []db.InsertCredentialEventParams
	sessions          []db.Session

	// lockAcquisitions records every account_id passed to
	// GetAccountByIDForUpdate. callOrder records the dispatch order of
	// querier methods relevant to the unlink-race test. Both are read by
	// TestMeIdentities_Unlink_AcquiresLockBeforeCheck to verify the
	// FOR UPDATE call happens BEFORE any read in the count check.
	lockAcquisitions []int32
	callOrder        []string

	// upstreamAvatars maps an upstream IdP id to the avatar source the
	// account inherited from it; avatarSource is the account's active one.
	upstreamAvatars map[int64]string
	avatarSource    pgtype.Text
	clearedAvatar   []db.ClearActiveAvatarParams
}

func newFakeIdentitiesQueries() *fakeIdentitiesQueries {
	return &fakeIdentitiesQueries{
		usableIdentityIDs: make(map[int64]struct{}),
	}
}

func (f *fakeIdentitiesQueries) GetAccountByIDForUpdate(_ context.Context, id int32) (db.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lockAcquisitions = append(f.lockAcquisitions, id)
	f.callOrder = append(f.callOrder, "GetAccountByIDForUpdate")
	return db.Account{ID: id, AvatarSource: f.avatarSource}, nil
}

func (f *fakeIdentitiesQueries) DeleteUnlinkedUpstreamAvatar(_ context.Context, arg db.DeleteUnlinkedUpstreamAvatarParams) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.identityRows {
		if r.AccountID == arg.AccountID && r.UpstreamIdpID == *arg.IdpID {
			return nil, nil
		}
	}
	source, ok := f.upstreamAvatars[*arg.IdpID]
	if !ok {
		return nil, nil
	}
	delete(f.upstreamAvatars, *arg.IdpID)
	return []string{source}, nil
}

func (f *fakeIdentitiesQueries) ClearActiveAvatar(_ context.Context, arg db.ClearActiveAvatarParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clearedAvatar = append(f.clearedAvatar, arg)
	f.avatarSource = pgtype.Text{String: arg.Source, Valid: true}
	return nil
}

func (f *fakeIdentitiesQueries) ListCredentialsByAccount(_ context.Context, accountID int32) ([]db.WebauthnCredential, error) {
	f.mu.Lock()
	f.callOrder = append(f.callOrder, "ListCredentialsByAccount")
	f.mu.Unlock()
	var out []db.WebauthnCredential
	for _, c := range f.webauthnRows {
		if c.AccountID == accountID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeIdentitiesQueries) GetPasswordCredential(_ context.Context, accountID int32) (db.PasswordCredential, error) {
	f.mu.Lock()
	f.callOrder = append(f.callOrder, "GetPasswordCredential")
	f.mu.Unlock()
	if f.passwordRow == nil || f.passwordRow.AccountID != accountID {
		return db.PasswordCredential{}, pgx.ErrNoRows
	}
	return *f.passwordRow, nil
}

func (f *fakeIdentitiesQueries) GetTOTPCredential(_ context.Context, accountID int32) (db.TotpCredential, error) {
	f.mu.Lock()
	f.callOrder = append(f.callOrder, "GetTOTPCredential")
	f.mu.Unlock()
	if f.totpRow == nil || f.totpRow.AccountID != accountID {
		return db.TotpCredential{}, pgx.ErrNoRows
	}
	return *f.totpRow, nil
}

func (f *fakeIdentitiesQueries) DeletePasswordCredential(_ context.Context, _ int32) error {
	return nil
}
func (f *fakeIdentitiesQueries) DeleteTOTPCredential(_ context.Context, _ int32) error { return nil }
func (f *fakeIdentitiesQueries) DeleteAllRecoveryCodesByAccount(_ context.Context, _ int32) error {
	return nil
}

func (f *fakeIdentitiesQueries) ListAccountIdentitiesByAccount(_ context.Context, accountID int32) ([]db.ListAccountIdentitiesByAccountRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.callOrder = append(f.callOrder, "ListAccountIdentitiesByAccount")
	var out []db.ListAccountIdentitiesByAccountRow
	for _, r := range f.identityRows {
		if r.AccountID == accountID {
			out = append(out, r)
		}
	}
	return out, nil
}

// CountUsableSignInFederation counts identity rows for the account whose
// upstream IdP is ENABLED (i.e., whose ID appears in usableIdentityIDs).
// This mirrors the production query's enabled=true filter, allowing tests to
// model the disabled-upstream scenario that triggered the regression.
func (f *fakeIdentitiesQueries) CountUsableSignInFederation(_ context.Context, accountID int32) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, r := range f.identityRows {
		if r.AccountID != accountID {
			continue
		}
		if _, ok := f.usableIdentityIDs[r.ID]; ok {
			n++
		}
	}
	return n, nil
}

func (f *fakeIdentitiesQueries) DeleteAccountIdentity(_ context.Context, arg db.DeleteAccountIdentityParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.callOrder = append(f.callOrder, "DeleteAccountIdentity")
	f.deletedIdentities = append(f.deletedIdentities, arg)
	keep := f.identityRows[:0]
	matched := false
	for _, r := range f.identityRows {
		if r.ID == arg.ID && r.AccountID == arg.AccountID {
			matched = true
			// Also remove from the usable set so CountUsableSignInFederation
			// reflects the post-delete state within the same (fake) transaction.
			delete(f.usableIdentityIDs, r.ID)
			continue
		}
		keep = append(keep, r)
	}
	f.identityRows = keep
	if !matched {
		// Mirror sqlc :one with RETURNING semantics: no row matched →
		// pgx.ErrNoRows, so the handler's not-found branch fires.
		return 0, pgx.ErrNoRows
	}
	return arg.ID, nil
}

func (f *fakeIdentitiesQueries) InsertCredentialEvent(_ context.Context, arg db.InsertCredentialEventParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, arg)
	return nil
}

func (f *fakeIdentitiesQueries) InsertSession(_ context.Context, arg db.InsertSessionParams) (db.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row := db.Session{ID: arg.ID, AccountID: arg.AccountID, AuthTime: arg.AuthTime, Amr: arg.Amr}
	f.sessions = append(f.sessions, row)
	return row, nil
}

func (f *fakeIdentitiesQueries) RevokeSession(_ context.Context, _ string) error { return nil }
func (f *fakeIdentitiesQueries) RevokeAllSessionsByAccount(_ context.Context, _ int32) error {
	return nil
}

// Compile-time guards.
var _ meIdentitiesQueries = (*fakeIdentitiesQueries)(nil)
var _ authn.FlowQueries = (*fakeIdentitiesQueries)(nil)

// --- list/unlink scaffold --------------------------------------------------

// newIdentitiesTestServer builds a minimal Server wired for the list+unlink
// handlers: a fake querier that doubles as revokeFlowOverride (the seam
// meIdentitiesQ() probes), a memory KV, and a real session store.
func newIdentitiesTestServer(t *testing.T) (*Server, *fakeIdentitiesQueries) {
	t.Helper()
	q := newFakeIdentitiesQueries()

	cfg := &configx.Config{
		SessionTTL: time.Hour,
		Auth: configx.AuthConfig{
			SudoTTL: 5 * time.Minute,
		},
	}

	kvStore := kv.NewMemoryStore()
	t.Cleanup(func() { _ = kvStore.Close() })

	auditWriter := audit.NewWriter(q)
	sessionStore := sessstore.NewSessionStore(kvStore, q, cfg.SessionTTL, cfg.SessionTTL)

	s := &Server{
		config:             cfg,
		kvStore:            kvStore,
		sessionStore:       sessionStore,
		rateLimiter:        authn.NewRateLimiter(),
		Audit:              auditWriter,
		revokeFlowOverride: q,
	}
	return s, q
}

func issueIdentitiesTestSession(t *testing.T, s *Server, accountID int32) (string, *authn.Session) {
	t.Helper()
	token, data, err := s.sessionStore.Issue(context.Background(), accountID, "127.0.0.1", "ua/test", []string{"hwk"}, nil, false)
	if err != nil {
		t.Fatalf("sessionStore.Issue: %v", err)
	}
	acct := &db.Account{ID: accountID, Username: "alice"}
	return token, &authn.Session{Account: acct, Token: token, Data: data}
}

func identitiesReq(t *testing.T, sess *authn.Session, method, path, body string) *http.Request {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	r.RemoteAddr = "127.0.0.1:5555"
	r = r.WithContext(authn.WithSession(r.Context(), sess))
	return r
}

func withRouteParam(r *http.Request, k, v string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add(k, v)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
}

// seedIdentity plants a federation identity row with an ENABLED upstream IdP
// (i.e., it is counted by CountUsableSignInFederation). Use seedDisabledIdentity
// for an identity whose upstream IdP is disabled and therefore not usable.
func seedIdentity(q *fakeIdentitiesQueries, id, idpID int64, accountID int32, slug, name, email string) {
	row := db.ListAccountIdentitiesByAccountRow{
		ID:             id,
		AccountID:      accountID,
		UpstreamIdpID:  idpID,
		UpstreamIss:    "https://op.example.com",
		UpstreamSub:    "sub-" + slug,
		IdpSlug:        slug,
		IdpDisplayName: name,
		LinkedAt:       pgtype.Timestamptz{Time: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		Protocol:       "oidc",
		UpstreamData:   []byte("{}"),
	}
	if email != "" {
		row.UpstreamEmail = pgtype.Text{String: email, Valid: true}
	}
	q.identityRows = append(q.identityRows, row)
	q.usableIdentityIDs[id] = struct{}{}
}

// seedDisabledIdentity plants a federation identity row whose upstream IdP is
// DISABLED. The row exists in identityRows (so the list endpoint returns it)
// but is NOT in usableIdentityIDs, so CountUsableSignInFederation does not
// count it — exactly as the production query filters on enabled=true.
func seedDisabledIdentity(q *fakeIdentitiesQueries, id, idpID int64, accountID int32, slug, name, email string) {
	row := db.ListAccountIdentitiesByAccountRow{
		ID:             id,
		AccountID:      accountID,
		UpstreamIdpID:  idpID,
		UpstreamIss:    "https://op.example.com",
		UpstreamSub:    "sub-" + slug,
		IdpSlug:        slug,
		IdpDisplayName: name,
		LinkedAt:       pgtype.Timestamptz{Time: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		Protocol:       "oidc",
		UpstreamData:   []byte("{}"),
	}
	if email != "" {
		row.UpstreamEmail = pgtype.Text{String: email, Valid: true}
	}
	q.identityRows = append(q.identityRows, row)
	// Do NOT add to usableIdentityIDs — disabled upstream.
}

// --- list tests ------------------------------------------------------------

type identityMetadataLogHook struct {
	mu      sync.Mutex
	entries []logrus.Fields
}

func (h *identityMetadataLogHook) Levels() []logrus.Level {
	return []logrus.Level{logrus.ErrorLevel}
}

func (h *identityMetadataLogHook) Fire(entry *logrus.Entry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	fields := make(logrus.Fields, len(entry.Data))
	for key, value := range entry.Data {
		fields[key] = value
	}
	h.entries = append(h.entries, fields)
	return nil
}

func TestMeIdentities_List_Empty(t *testing.T) {
	s, _ := newIdentitiesTestServer(t)
	const accountID int32 = 42
	_, sess := issueIdentitiesTestSession(t, s, accountID)

	r := identitiesReq(t, sess, http.MethodGet, "/api/prohibitorum/me/identities", "")
	w := httptest.NewRecorder()
	s.handleMeIdentitiesListHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d (body=%s)", w.Code, w.Body.String())
	}
	if got := strings.TrimSpace(w.Body.String()); got != `[]` {
		t.Errorf("body: want [], got %q", got)
	}
}

func TestMeIdentities_List_TwoRows(t *testing.T) {
	s, q := newIdentitiesTestServer(t)
	const accountID int32 = 42
	seedIdentity(q, 1, 100, accountID, "google", "Google", "alice@example.com")
	q.identityRows[0].UpstreamData = []byte(`{"tenant":"example"}`)
	seedIdentity(q, 2, 101, accountID, "github", "GitHub", "")
	_, sess := issueIdentitiesTestSession(t, s, accountID)

	r := identitiesReq(t, sess, http.MethodGet, "/api/prohibitorum/me/identities", "")
	w := httptest.NewRecorder()
	s.handleMeIdentitiesListHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d (body=%s)", w.Code, w.Body.String())
	}
	var got []contract.AccountIdentityView
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v (body=%s)", err, w.Body.String())
	}
	if len(got) != 2 {
		t.Fatalf("rows: want 2, got %d (body=%s)", len(got), w.Body.String())
	}
	if got[0].ProviderSlug != "google" || got[0].ProviderDisplayName != "Google" || got[0].Protocol != "oidc" {
		t.Errorf("row[0]: %+v", got[0])
	}
	if got[0].Email == nil || *got[0].Email != "alice@example.com" {
		t.Errorf("row[0] email: want alice@example.com, got %v", got[0].Email)
	}
	if got[0].Data["tenant"] != "example" {
		t.Errorf("row[0] data: %+v", got[0].Data)
	}
	if got[1].ProviderSlug != "github" {
		t.Errorf("row[1] slug: %s", got[1].ProviderSlug)
	}
	if got[1].Email != nil {
		t.Errorf("row[1] email: want nil, got %v", got[1].Email)
	}
	if got[0].LinkedAt.IsZero() {
		t.Error("linkedAt is zero")
	}
}

func TestMeIdentities_List_MalformedMetadataContinuesAndLogsSafeFields(t *testing.T) {
	s, q := newIdentitiesTestServer(t)
	const accountID int32 = 42
	seedIdentity(q, 1, 100, accountID, "vrchat", "VRChat", "")
	seedIdentity(q, 2, 101, accountID, "steam", "Steam", "")
	q.identityRows[0].Protocol = "vrchat"
	q.identityRows[0].UpstreamData = []byte(`{"token":{"secret":"must-not-log"}}`)
	q.identityRows[1].Protocol = "steam"
	q.identityRows[1].UpstreamData = []byte(`{"steamId":"76561198000000000"}`)
	_, sess := issueIdentitiesTestSession(t, s, accountID)

	logger := logrus.StandardLogger()
	oldHooks := logger.ReplaceHooks(make(logrus.LevelHooks))
	hook := &identityMetadataLogHook{}
	logger.AddHook(hook)
	defer logger.ReplaceHooks(oldHooks)

	r := identitiesReq(t, sess, http.MethodGet, "/api/prohibitorum/me/identities", "")
	w := httptest.NewRecorder()
	s.handleMeIdentitiesListHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status: want 200, got %d (body=%s)", w.Code, w.Body.String())
	}
	var got []contract.AccountIdentityView
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 2 || len(got[0].Data) != 0 || got[1].Data["steamId"] != "76561198000000000" {
		t.Fatalf("projected identities = %+v", got)
	}
	if strings.Contains(w.Body.String(), "must-not-log") {
		t.Fatalf("malformed raw metadata leaked to response: %s", w.Body.String())
	}

	hook.mu.Lock()
	defer hook.mu.Unlock()
	if len(hook.entries) != 1 {
		t.Fatalf("metadata error logs = %d, want 1", len(hook.entries))
	}
	fields := hook.entries[0]
	if len(fields) != 3 ||
		fields["event"] != "identity_metadata_invalid" ||
		fields["identity_id"] != int64(1) ||
		fields["provider_id"] != int64(100) {
		t.Fatalf("metadata log fields = %+v", fields)
	}
	if strings.Contains(fmt.Sprint(fields), "must-not-log") {
		t.Fatalf("raw metadata leaked to log fields: %+v", fields)
	}
}

// --- unlink tests ----------------------------------------------------------

func TestMeIdentities_Unlink_SudoGated(t *testing.T) {
	s, q := newIdentitiesTestServer(t)
	const accountID int32 = 42
	seedIdentity(q, 1, 100, accountID, "google", "Google", "alice@example.com")
	// Give the account a webauthn credential so the last-method check would
	// pass — that way a 401 here can only be the sudo gate firing.
	q.webauthnRows = []db.WebauthnCredential{{ID: 1, AccountID: accountID}}
	_, sess := issueIdentitiesTestSession(t, s, accountID)
	// Backdate IssuedAt so the recent-auth window doesn't apply; no SudoUntil
	// set, so the gate must deny with sudo_required.
	sess.Data.IssuedAt = time.Now().Add(-(s.config.Auth.SudoTTL + time.Minute))

	r := identitiesReq(t, sess, http.MethodPost, "/api/prohibitorum/me/identities/1/unlink", "")
	r = withRouteParam(r, "id", "1")
	w := httptest.NewRecorder()
	s.handleMeIdentitiesUnlinkHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status: want 401, got %d (body=%s)", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w.Body.Bytes())
	if body["code"] != "sudo_required" {
		t.Errorf("code: want sudo_required, got %v", body["code"])
	}
	if len(q.deletedIdentities) != 0 {
		t.Errorf("identity must not be deleted on sudo-gate fail")
	}
}

func TestMeIdentities_Unlink_LastMethod_Rejected(t *testing.T) {
	s, q := newIdentitiesTestServer(t)
	const accountID int32 = 42
	// Single federation identity, no webauthn, no password+TOTP.
	seedIdentity(q, 1, 100, accountID, "google", "Google", "alice@example.com")
	token, sess := issueIdentitiesTestSession(t, s, accountID)
	grantFreshSudo(t, s, accountID, token)
	sess.Data.SudoUntil = time.Now().Add(5 * time.Minute)

	r := identitiesReq(t, sess, http.MethodPost, "/api/prohibitorum/me/identities/1/unlink", "")
	r = withRouteParam(r, "id", "1")
	w := httptest.NewRecorder()
	s.handleMeIdentitiesUnlinkHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status: want 400, got %d (body=%s)", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w.Body.Bytes())
	if body["code"] != "last_sign_in_method" {
		t.Errorf("code: want last_sign_in_method, got %v", body["code"])
	}
	// With the delete-then-check pattern the delete fires within the tx but
	// commit() is never reached on rejection, so the DB-level delete is rolled
	// back. The in-memory fake uses a no-op rollback (no real tx), so we cannot
	// assert the row is still present; instead we verify that no EventUnlink
	// audit was emitted (audit is written post-commit, which never ran here).
	for _, ev := range q.events {
		if ev.Event == audit.EventUnlink {
			t.Errorf("no audit EventUnlink expected when unlink is refused; got %+v", ev)
		}
	}
}

// TestMeIdentities_Unlink_EnabledIdentity_DisabledSibling_Rejected is the
// regression test for the bug found in the final review of the backend-
// hardening cycle. The account has two federation identity rows:
//   - id=1: upstream IdP ENABLED (usable for sign-in)
//   - id=2: upstream IdP DISABLED (link exists but cannot be used to sign in)
//
// No passkey, no password+TOTP. With the old check-then-delete logic
// (federationStillAvailable := len(identities) > 1), the raw count of 2
// made the gate pass, allowing the unlink of identity id=1. That left the
// account with only a disabled-upstream link → zero usable sign-in methods
// → admin recovery required (self-lockout). The fix uses delete-then-check
// with AvailableMethods (which calls CountUsableSignInFederation and excludes
// disabled-upstream links), so the post-delete usable count is 0 and the
// unlink is REFUSED.
func TestMeIdentities_Unlink_EnabledIdentity_DisabledSibling_Rejected(t *testing.T) {
	s, q := newIdentitiesTestServer(t)
	const accountID int32 = 42
	// id=1: enabled upstream — the one the caller wants to unlink.
	seedIdentity(q, 1, 100, accountID, "google", "Google", "alice@example.com")
	// id=2: disabled upstream — present as a row but not usable for sign-in.
	seedDisabledIdentity(q, 2, 101, accountID, "github-disabled", "GitHub (disabled)", "")
	// No webauthn, no password+TOTP.
	token, sess := issueIdentitiesTestSession(t, s, accountID)
	grantFreshSudo(t, s, accountID, token)
	sess.Data.SudoUntil = time.Now().Add(5 * time.Minute)

	r := identitiesReq(t, sess, http.MethodPost, "/api/prohibitorum/me/identities/1/unlink", "")
	r = withRouteParam(r, "id", "1")
	w := httptest.NewRecorder()
	s.handleMeIdentitiesUnlinkHTTP(w, r)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status: want 400 (last_sign_in_method), got %d (body=%s)", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w.Body.Bytes())
	if body["code"] != "last_sign_in_method" {
		t.Errorf("code: want last_sign_in_method, got %v", body["code"])
	}
	// The delete must have been rolled back (fake's in-memory rollback: the
	// identity is still present because the fake's no-op rollback means we
	// assert indirectly — the identity must NOT be in deletedIdentities only
	// if the handler refused before recording it; BUT with delete-then-check
	// the delete IS recorded in deletedIdentities even though the tx rolls
	// back. What matters: the identity is still in identityRows (simulating
	// rollback, the fake does not undo the row removal on rollback since the
	// test path uses a no-op rollback). We therefore assert that no audit
	// EventUnlink was emitted (audit happens post-commit, which never ran).
	for _, ev := range q.events {
		if ev.Event == audit.EventUnlink {
			t.Errorf("no audit EventUnlink expected when unlink is refused; got %+v", ev)
		}
	}
}

func TestMeIdentities_Unlink_WithBackup_204(t *testing.T) {
	s, q := newIdentitiesTestServer(t)
	const accountID int32 = 42
	seedIdentity(q, 1, 100, accountID, "google", "Google", "alice@example.com")
	// Backup factor: a webauthn credential.
	q.webauthnRows = []db.WebauthnCredential{{ID: 1, AccountID: accountID}}
	token, sess := issueIdentitiesTestSession(t, s, accountID)
	grantFreshSudo(t, s, accountID, token)
	sess.Data.SudoUntil = time.Now().Add(5 * time.Minute)

	r := identitiesReq(t, sess, http.MethodPost, "/api/prohibitorum/me/identities/1/unlink", "")
	r = withRouteParam(r, "id", "1")
	w := httptest.NewRecorder()
	s.handleMeIdentitiesUnlinkHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status: want 204, got %d (body=%s)", w.Code, w.Body.String())
	}
	if len(q.deletedIdentities) != 1 {
		t.Fatalf("deleted identities: want 1, got %d", len(q.deletedIdentities))
	}
	if q.deletedIdentities[0].ID != 1 || q.deletedIdentities[0].AccountID != accountID {
		t.Errorf("delete params: %+v", q.deletedIdentities[0])
	}
	// Audit row: factor=federation_oidc, event=unlink, detail carries
	// identity_id, idp_slug, upstream_iss, upstream_sub.
	found := false
	for _, ev := range q.events {
		if ev.Factor != string(audit.FactorFederationOIDC) || ev.Event != audit.EventUnlink {
			continue
		}
		var detail map[string]any
		_ = json.Unmarshal(ev.Detail, &detail)
		if v, ok := detail["identity_id"]; !ok || toInt64(v) != 1 {
			continue
		}
		if detail["idp_slug"] != "google" {
			t.Errorf("audit detail idp_slug: want google, got %v", detail["idp_slug"])
		}
		if detail["upstream_iss"] != "https://op.example.com" {
			t.Errorf("audit detail upstream_iss: want https://op.example.com, got %v", detail["upstream_iss"])
		}
		if detail["upstream_sub"] != "sub-google" {
			t.Errorf("audit detail upstream_sub: want sub-google, got %v", detail["upstream_sub"])
		}
		found = true
		break
	}
	if !found {
		t.Errorf("audit: missing unlink row with identity_id=1; events=%+v", q.events)
	}
}

// TestMeIdentities_Unlink_ForeignID_404 closes audit finding M1-di: the
// previous DeleteAccountIdentity was :exec and silently no-op'd on a
// stranger's identity id; the handler still returned 204 and emitted a
// misleading EventUnlink. Now :one with RETURNING — pgx.ErrNoRows →
// 404 credential_not_found, NO audit row.
func TestMeIdentities_Unlink_ForeignID_404(t *testing.T) {
	s, q := newIdentitiesTestServer(t)
	const accountID int32 = 42
	// Seed an identity owned by a DIFFERENT account; the unlink request
	// targets identity id=1 but its account_id is the foreign one.
	seedIdentity(q, 1, 100, accountID+1 /* foreign */, "google", "Google", "alice@example.com")
	// Give the requesting account a webauthn credential so the last-method
	// gate doesn't fire (we want the no-row branch, not the gate).
	q.webauthnRows = []db.WebauthnCredential{{ID: 1, AccountID: accountID}}
	token, sess := issueIdentitiesTestSession(t, s, accountID)
	grantFreshSudo(t, s, accountID, token)
	sess.Data.SudoUntil = time.Now().Add(5 * time.Minute)

	r := identitiesReq(t, sess, http.MethodPost, "/api/prohibitorum/me/identities/1/unlink", "")
	r = withRouteParam(r, "id", "1")
	w := httptest.NewRecorder()
	s.handleMeIdentitiesUnlinkHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status: want 404, got %d (body=%s)", w.Code, w.Body.String())
	}
	for _, ev := range q.events {
		if ev.Event == audit.EventUnlink {
			t.Errorf("no audit unlink expected on foreign-id, got %+v", ev)
		}
	}
}

func TestMeIdentities_Unlink_TwoIdentities_204(t *testing.T) {
	s, q := newIdentitiesTestServer(t)
	const accountID int32 = 42
	// Two federation identities, no other factors. Unlinking one leaves
	// federation_oidc still in the methods set, so it's allowed.
	seedIdentity(q, 1, 100, accountID, "google", "Google", "alice@example.com")
	seedIdentity(q, 2, 101, accountID, "github", "GitHub", "")
	token, sess := issueIdentitiesTestSession(t, s, accountID)
	grantFreshSudo(t, s, accountID, token)
	sess.Data.SudoUntil = time.Now().Add(5 * time.Minute)

	r := identitiesReq(t, sess, http.MethodPost, "/api/prohibitorum/me/identities/1/unlink", "")
	r = withRouteParam(r, "id", "1")
	w := httptest.NewRecorder()
	s.handleMeIdentitiesUnlinkHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status: want 204, got %d (body=%s)", w.Code, w.Body.String())
	}
	if len(q.deletedIdentities) != 1 {
		t.Fatalf("deleted identities: want 1, got %d", len(q.deletedIdentities))
	}
}

func TestMeIdentities_Unlink_BadID(t *testing.T) {
	s, q := newIdentitiesTestServer(t)
	const accountID int32 = 42
	seedIdentity(q, 1, 100, accountID, "google", "Google", "alice@example.com")
	q.webauthnRows = []db.WebauthnCredential{{ID: 1, AccountID: accountID}}
	token, sess := issueIdentitiesTestSession(t, s, accountID)
	grantFreshSudo(t, s, accountID, token)
	sess.Data.SudoUntil = time.Now().Add(5 * time.Minute)

	r := identitiesReq(t, sess, http.MethodPost, "/api/prohibitorum/me/identities/abc/unlink", "")
	r = withRouteParam(r, "id", "abc")
	w := httptest.NewRecorder()
	s.handleMeIdentitiesUnlinkHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status: want 400, got %d (body=%s)", w.Code, w.Body.String())
	}
}

// TestMeIdentities_Unlink_AcquiresLockBeforeCheck verifies the race-fix from
// the M3 audit finding: handleMeIdentitiesUnlinkHTTP must acquire a row-level
// lock on the account (via GetAccountByIDForUpdate) BEFORE running the
// last-sign-in-method count check and BEFORE the DeleteAccountIdentity write.
//
// The in-memory fake doesn't truly serialize concurrent requests; the actual
// race-prevention is DB-enforced (Postgres holds the FOR UPDATE row lock for
// the duration of the transaction, blocking concurrent unlinks on the same
// account). What we CAN assert here is dispatch order — the lock-acquire
// query must run first. The smoke-level test exercises real PG concurrency.
func TestMeIdentities_Unlink_AcquiresLockBeforeCheck(t *testing.T) {
	s, q := newIdentitiesTestServer(t)
	const accountID int32 = 42
	seedIdentity(q, 1, 100, accountID, "google", "Google", "alice@example.com")
	// Backup factor so the count check passes and the delete actually fires —
	// otherwise we'd only see the lock acquisition, no delete.
	q.webauthnRows = []db.WebauthnCredential{{ID: 1, AccountID: accountID}}
	token, sess := issueIdentitiesTestSession(t, s, accountID)
	grantFreshSudo(t, s, accountID, token)
	sess.Data.SudoUntil = time.Now().Add(5 * time.Minute)

	r := identitiesReq(t, sess, http.MethodPost, "/api/prohibitorum/me/identities/1/unlink", "")
	r = withRouteParam(r, "id", "1")
	w := httptest.NewRecorder()
	s.handleMeIdentitiesUnlinkHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status: want 204, got %d (body=%s)", w.Code, w.Body.String())
	}

	// Lock acquired exactly once, on the right account.
	if len(q.lockAcquisitions) != 1 {
		t.Fatalf("lockAcquisitions: want 1 call, got %d (%v)", len(q.lockAcquisitions), q.lockAcquisitions)
	}
	if q.lockAcquisitions[0] != accountID {
		t.Errorf("lockAcquisitions[0]: want %d, got %d", accountID, q.lockAcquisitions[0])
	}

	// GetAccountByIDForUpdate is the FIRST querier call in the unlink path
	// (i.e., it precedes the count-check reads and the delete write).
	if len(q.callOrder) == 0 || q.callOrder[0] != "GetAccountByIDForUpdate" {
		t.Fatalf("first querier call: want GetAccountByIDForUpdate, got %v", q.callOrder)
	}

	// DeleteAccountIdentity must come AFTER the lock acquisition.
	lockIdx, deleteIdx := -1, -1
	for i, c := range q.callOrder {
		if c == "GetAccountByIDForUpdate" && lockIdx == -1 {
			lockIdx = i
		}
		if c == "DeleteAccountIdentity" && deleteIdx == -1 {
			deleteIdx = i
		}
	}
	if lockIdx < 0 {
		t.Fatalf("GetAccountByIDForUpdate not in callOrder: %v", q.callOrder)
	}
	if deleteIdx < 0 {
		t.Fatalf("DeleteAccountIdentity not in callOrder: %v", q.callOrder)
	}
	if lockIdx >= deleteIdx {
		t.Errorf("lock must be acquired before delete: lockIdx=%d deleteIdx=%d order=%v",
			lockIdx, deleteIdx, q.callOrder)
	}
}

// --- link/begin + link/callback tests --------------------------------------
//
// These reuse the federation harness from handle_federation_test.go: same OP
// mock, same fakeFedQueries (already widened for InsertAccountIdentity), same
// real Federator. The harness mounts both /me/identities/link/* routes
// alongside the public /auth/federation/* routes so the no-follow client can
// step through begin → authorize → callback.

func mountLinkRoutes(h *fedTestHarness) *httptest.Server {
	h.t.Helper()
	r := chi.NewRouter()
	r.Get("/api/prohibitorum/auth/federation/{slug}/login", h.s.handleFederationLoginHTTP)
	r.Get("/api/prohibitorum/auth/federation/{slug}/callback", h.s.handleFederationCallbackHTTP)
	r.Post("/api/prohibitorum/me/identities/link/{slug}/begin", withSessionMW(h.s, h.linkAccountID, h.linkToken, h.s.handleMeIdentitiesLinkBeginHTTP))
	r.Get("/api/prohibitorum/me/identities/link/{slug}/callback", withSessionMW(h.s, h.linkAccountID, h.linkToken, h.s.handleMeIdentitiesLinkCallbackHTTP))
	srv := httptest.NewServer(r)
	h.t.Cleanup(srv.Close)
	// Rewire the federator's publicOrigin to the new server URL so the
	// link-callback redirect_uri targets this httptest origin.
	h.s.federationService = newTestFederationService(h.t, h.q, h.s.kvStore, h.s.Audit, map[int][]byte{1: fedTestDEK}, srv.URL, fedTestFedCfg().StateTTL)
	return srv
}

func fedTestFedCfg() configx.FederationConfig {
	return configx.FederationConfig{
		StateTTL:      5 * time.Minute,
		DefaultScopes: []string{"openid", "profile", "email"},
	}
}

// withSessionMW wraps a handler so the request carries a *authn.Session for
// accountID under sessionToken. The real LoadSession middleware isn't wired
// here; this mirrors what it would do.
func withSessionMW(s *Server, accountID int32, sessionToken string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, _, err := s.sessionStore.Load(r.Context(), accountID, sessionToken, "127.0.0.1", "ua/test")
		if err != nil {
			http.Error(w, "session load: "+err.Error(), http.StatusUnauthorized)
			return
		}
		acct := &db.Account{ID: accountID, Username: "alice"}
		sess := &authn.Session{Account: acct, Token: sessionToken, Data: data}
		r = r.WithContext(authn.WithSession(r.Context(), sess))
		next(w, r)
	}
}

// extendHarness adds session + token fields onto fedTestHarness so the link
// tests can drive a logged-in flow. Setting these is a side-effect of
// newLinkTestHarness.
func newLinkTestHarness(t *testing.T) *fedTestHarness {
	h := newFederationTestServer(t)
	// Plant a session for accountID=900.
	const accountID int32 = 900
	token, _, err := h.s.sessionStore.Issue(context.Background(), accountID, "127.0.0.1", "ua/test", []string{"hwk"}, nil, false)
	if err != nil {
		t.Fatalf("sessionStore.Issue: %v", err)
	}
	h.linkAccountID = accountID
	h.linkToken = token
	// Replace the original test server with one that also mounts the link
	// routes. The fed handlers still work — they hang off the same Server.
	h.srvTS.Close() // ditch the federation-only server.
	h.srvTS = mountLinkRoutes(h)
	h.origin = h.srvTS.URL
	return h
}

// grantSudoOnSession stamps SudoUntil so the link/begin handler accepts the
// session. Mirrors grantFreshSudo but reads the token from the harness.
func (h *fedTestHarness) grantSudoOnSession(t *testing.T) {
	t.Helper()
	current, _, err := h.s.sessionStore.Load(context.Background(), h.linkAccountID, h.linkToken, "127.0.0.1", "ua/test")
	if err != nil {
		t.Fatalf("session load: %v", err)
	}
	current.SudoUntil = time.Now().Add(5 * time.Minute)
	if err := h.s.sessionStore.Save(context.Background(), h.linkAccountID, h.linkToken, current); err != nil {
		t.Fatalf("session save: %v", err)
	}
}

// driveLinkBegin posts /me/identities/link/{slug}/begin. Returns the
// upstream address from a 200 body (empty otherwise) and the response.
func (h *fedTestHarness) driveLinkBegin(t *testing.T, slug, returnTo string) (string, *http.Response) {
	t.Helper()
	u := h.srvTS.URL + "/api/prohibitorum/me/identities/link/" + slug + "/begin"
	payload, _ := json.Marshal(map[string]string{"returnTo": returnTo})
	resp, err := h.client.Post(u, "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST %s: %v", u, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		return "", resp
	}
	var body struct {
		Redirect string `json:"redirect"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode begin body: %v", err)
	}
	return body.Redirect, resp
}

// hitLinkCallback hits /me/identities/link/{slug}/callback.
func (h *fedTestHarness) hitLinkCallback(t *testing.T, slug string, q url.Values) *http.Response {
	t.Helper()
	u := h.srvTS.URL + "/api/prohibitorum/me/identities/link/" + slug + "/callback?" + q.Encode()
	resp, err := h.client.Get(u)
	if err != nil {
		t.Fatalf("GET /link/callback: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestMeIdentities_LinkBegin_SudoGated(t *testing.T) {
	h := newLinkTestHarness(t)
	// No grantSudoOnSession — the gate must fire.

	_, resp := h.driveLinkBegin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status: want 401, got %d", resp.StatusCode)
	}
	body := decodeErrBody(t, resp)
	if body.Code != "sudo_required" {
		t.Errorf("code: want sudo_required, got %q", body.Code)
	}
}

func TestMeIdentities_LinkBegin_HappyPath(t *testing.T) {
	h := newLinkTestHarness(t)
	h.grantSudoOnSession(t)

	loc, resp := h.driveLinkBegin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: want 200, got %d", resp.StatusCode)
	}
	if !strings.HasPrefix(loc, h.opTS.URL+"/authorize") {
		t.Errorf("Location prefix: want %q, got %q", h.opTS.URL+"/authorize", loc)
	}
	// State should be stashed under LinkKey (not LoginKey) with
	// LinkingAccountID set to our session account.
	u, _ := url.Parse(loc)
	state := u.Query().Get("state")
	if state == "" {
		t.Fatal("state missing from authorize URL")
	}
	blob, err := h.s.kvStore.Get(context.Background(), fedoidc.FlowKey(state))
	if err != nil {
		t.Fatalf("state not under LinkKey: %v", err)
	}
	fs, err := fedoidc.DecodeFlowState(blob)
	if err != nil {
		t.Fatalf("DecodeFedState: %v", err)
	}
	if fs.LinkAccountID == nil || *fs.LinkAccountID != h.linkAccountID {
		t.Errorf("LinkAccountID: want %d, got %v", h.linkAccountID, fs.LinkAccountID)
	}
}

func TestMeIdentities_LinkBegin_LookupFailureReturnsStateInvalid(t *testing.T) {
	h := newLinkTestHarness(t)
	h.grantSudoOnSession(t)
	h.q.idpSlugErr = errors.New("database unavailable")

	_, resp := h.driveLinkBegin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status: want 401, got %d", resp.StatusCode)
	}
	if body := decodeErrBody(t, resp); body.Code != "federation_state_invalid" {
		t.Fatalf("code = %q, want the opaque federation_state_invalid rather than the provider-store failure", body.Code)
	}
}

func TestMeIdentities_LinkBegin_InvalidReturnTo(t *testing.T) {
	h := newLinkTestHarness(t)
	h.grantSudoOnSession(t)

	_, resp := h.driveLinkBegin(t, "mockop", "https://evil.example.com/")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: want 400, got %d", resp.StatusCode)
	}
	if body := decodeErrBody(t, resp); body.Code != "invalid_return_to" {
		t.Errorf("code: want invalid_return_to, got %q", body.Code)
	}
}

// The begin is a POST from the page: a GET (the old navigation form) no
// longer starts a link.
func TestMeIdentities_LinkBegin_GetNotRouted(t *testing.T) {
	h := newLinkTestHarness(t)
	h.grantSudoOnSession(t)

	resp, err := h.client.Get(h.srvTS.URL + "/api/prohibitorum/me/identities/link/mockop/begin?return_to=/me")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET begin status = %d, want 405", resp.StatusCode)
	}
}

func TestMeIdentities_LinkCallback_HappyPath(t *testing.T) {
	h := newLinkTestHarness(t)
	h.grantSudoOnSession(t)
	// Pre-existing account a (linkAccountID=900) — federator will look up
	// its row by ID to log the link. Pre-seed accountByIDResults.
	h.q.accountByIDResults[h.linkAccountID] = db.Account{ID: h.linkAccountID, Username: "alice"}
	// The harness's session creation has already inserted one db.Session
	// row. Snapshot the count so the post-callback assertion only counts
	// rows added by the link flow itself.
	sessionsBefore := len(h.q.sessions)

	loc, resp := h.driveLinkBegin(t, "mockop", "/me/identities")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("begin: want 200, got %d", resp.StatusCode)
	}
	code, state, iss := driveAuthorize(t, loc)

	q := url.Values{}
	q.Set("code", code)
	q.Set("state", state)
	q.Set("iss", iss)
	resp = h.hitLinkCallback(t, "mockop", q)

	if resp.StatusCode != http.StatusFound {
		body, _ := readAll(resp.Body)
		t.Fatalf("callback: want 302, got %d (body=%s)", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Location"); got != "/security" {
		t.Errorf("Location: want /security, got %q", got)
	}
	// The terminal success clears the anti-forgery cookie but never issues a
	// replacement session.
	clearedFedState := false
	for _, c := range resp.Cookies() {
		if isSessionCookie(c) {
			t.Errorf("link callback must not set session cookie; got %s=%s", c.Name, c.Value)
		}
		if c.Name == sessstore.FedStateCookieName && c.MaxAge < 0 && c.Value == "" {
			clearedFedState = true
		}
	}
	if !clearedFedState {
		t.Fatal("successful link callback did not clear federation state cookie")
	}
	// One identity insert for our session account.
	if len(h.q.insertIdentitys) != 1 {
		t.Fatalf("identities inserted: want 1, got %d", len(h.q.insertIdentitys))
	}
	if h.q.insertIdentitys[0].AccountID != h.linkAccountID {
		t.Errorf("inserted identity account: want %d, got %d", h.linkAccountID, h.q.insertIdentitys[0].AccountID)
	}
	// Exactly ONE EventLink audit row (emitted by the federator, not the
	// handler). No duplicates.
	linkRows := 0
	for _, ev := range h.q.events {
		if ev.Factor == string(audit.FactorFederationOIDC) && ev.Event == audit.EventLink {
			linkRows++
		}
	}
	if linkRows != 1 {
		t.Errorf("EventLink audit rows: want 1, got %d (events=%+v)", linkRows, h.q.events)
	}
	// No NEW session insert — link flow never calls sessionStore.Issue.
	if len(h.q.sessions) != sessionsBefore {
		t.Errorf("sessions inserted by link flow: want 0, got %d", len(h.q.sessions)-sessionsBefore)
	}
}

func TestMeIdentities_SteamLinkHTTPFlow(t *testing.T) {
	h := newLinkTestHarness(t)
	provider := seedSteamProvider(t, h)
	h.grantSudoOnSession(t)
	h.q.accountByIDResults[h.linkAccountID] = db.Account{ID: h.linkAccountID, Username: "alice"}
	avatars := &serverAvatarRecorder{}
	h.s.federationService.SetAvatarManager(avatars)
	sessionsBefore := len(h.q.sessions)

	loc, resp := h.driveLinkBegin(t, provider.Slug, "/me/identities")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("begin status = %d, want 200", resp.StatusCode)
	}
	actionURL, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{
		"state":       {actionURL.Query().Get("state")},
		"openid.mode": {"id_res"},
	}
	resp = h.hitLinkCallback(t, provider.Slug, q)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/security" {
		t.Fatalf("callback status/location = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if len(h.q.insertIdentitys) != 1 ||
		h.q.insertIdentitys[0].AccountID != h.linkAccountID ||
		h.q.insertIdentitys[0].UpstreamIss != federationsteam.Issuer ||
		h.q.insertIdentitys[0].UpstreamSub != "76561198000000000" {
		t.Fatalf("linked Steam identity = %+v", h.q.insertIdentitys)
	}
	if len(h.q.sessions) != sessionsBefore {
		t.Fatalf("Steam link inserted %d sessions", len(h.q.sessions)-sessionsBefore)
	}
	if avatars.calls != 1 || avatars.account != h.linkAccountID {
		t.Fatalf("Steam link refreshed avatar %d times for account %d, want once for %d", avatars.calls, avatars.account, h.linkAccountID)
	}
}

func TestMeIdentities_LinkCallback_SessionSwap(t *testing.T) {
	h := newLinkTestHarness(t)
	h.grantSudoOnSession(t)

	// Start link as accountID=900.
	loc, resp := h.driveLinkBegin(t, "mockop", "/me/identities")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("begin: want 200, got %d", resp.StatusCode)
	}
	code, state, iss := driveAuthorize(t, loc)

	// Swap the session: tear down the existing routes and remount with a
	// DIFFERENT account on the session, then hit /callback. The federator's
	// FedState carries linking_account_id=900; current session carries 901
	// → state.LinkingAccountID != currentAccountID, federator emits
	// session_swap audit row + ErrFederationStateInvalid.
	const otherAccountID int32 = 901
	otherToken, _, err := h.s.sessionStore.Issue(context.Background(), otherAccountID, "127.0.0.1", "ua/test", []string{"hwk"}, nil, false)
	if err != nil {
		t.Fatalf("session issue (other): %v", err)
	}
	h.srvTS.Close()
	h.linkAccountID = otherAccountID
	h.linkToken = otherToken
	h.srvTS = mountLinkRoutes(h)
	h.origin = h.srvTS.URL

	q := url.Values{}
	q.Set("code", code)
	q.Set("state", state)
	q.Set("iss", iss)
	resp = h.hitLinkCallback(t, "mockop", q)

	// Browser-navigated error path now redirects to SPA /error page.
	if resp.StatusCode != http.StatusFound {
		body, _ := readAll(resp.Body)
		t.Fatalf("callback: want 302, got %d (body=%s)", resp.StatusCode, body)
	}
	callbackLoc := resp.Header.Get("Location")
	if !strings.HasPrefix(callbackLoc, "/error?error=federation_state_invalid&ref=") {
		t.Errorf("Location: want /error?error=federation_state_invalid&ref=…, got %q", callbackLoc)
	}
	for _, c := range resp.Cookies() {
		if c.Name == sessstore.FedStateCookieName && c.MaxAge < 0 {
			t.Fatal("retryable link failure cleared federation state cookie")
		}
	}
	// Federator emits a fail audit row with reason=session_swap.
	found := false
	for _, ev := range h.q.events {
		if ev.Factor != string(audit.FactorFederationOIDC) || ev.Event != audit.EventFail {
			continue
		}
		var detail map[string]any
		_ = json.Unmarshal(ev.Detail, &detail)
		if detail["reason"] == "session_swap" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("audit: missing session_swap fail row; events=%+v", h.q.events)
	}
	// No identity must have been inserted.
	if len(h.q.insertIdentitys) != 0 {
		t.Errorf("identities inserted: want 0 on session swap, got %d", len(h.q.insertIdentitys))
	}
}

func TestMeIdentities_LinkCallback_MissingStateDoesNotAudit(t *testing.T) {
	h := newLinkTestHarness(t)

	q := url.Values{}
	q.Set("state", "")
	q.Set("code", "abc")
	resp := h.hitLinkCallback(t, "mockop", q)
	// Browser-navigated error path now redirects to SPA /error page.
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: want 302, got %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/error?error=federation_state_invalid&ref=") {
		t.Errorf("Location: want /error?error=federation_state_invalid&ref=…, got %q", loc)
	}
	for _, ev := range h.q.events {
		if ev.Factor == string(audit.FactorFederationOIDC) && ev.Event == audit.EventFail {
			t.Fatalf("empty callback emitted federation failure audit: %+v", h.q.events)
		}
	}
}

func TestMeIdentities_LinkCallback_NonemptyUnknownStateAuditsAccount(t *testing.T) {
	h := newLinkTestHarness(t)

	q := url.Values{}
	q.Set("state", "nonempty-unknown-state")
	q.Set("code", "abc")
	resp := h.hitLinkCallback(t, "mockop", q)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: want 302, got %d", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/error?error=federation_state_invalid&ref=") {
		t.Errorf("Location: want /error?error=federation_state_invalid&ref=…, got %q", loc)
	}
	for _, ev := range h.q.events {
		if ev.Factor != string(audit.FactorFederationOIDC) || ev.Event != audit.EventFail {
			continue
		}
		var detail map[string]any
		if err := json.Unmarshal(ev.Detail, &detail); err != nil {
			t.Fatal(err)
		}
		if detail["reason"] == string(fedoidc.FailureStateInvalid) &&
			ev.AccountID != nil && *ev.AccountID == h.linkAccountID {
			return
		}
	}
	t.Fatalf("audit: missing account-attributed state_invalid row; events=%+v", h.q.events)
}

// TestMeIdentities_LinkCallback_EmptyQueryNoRelayForCodeFlow pins the
// provider gate on the link callback: a code-flow provider answers the
// empty-query hit with the state-invalid redirect, as it did before the relay
// page existed — the relay page belongs to the implicit response types.
func TestMeIdentities_LinkCallback_EmptyQueryNoRelayForCodeFlow(t *testing.T) {
	h := newLinkTestHarness(t)
	resp, err := h.client.Get(h.srvTS.URL + "/api/prohibitorum/me/identities/link/mockop/callback")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "/error?error=federation_state_invalid&ref=") {
		t.Fatalf("empty link callback: status %d, Location %q; want the state-invalid redirect, not the relay page", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// TestMeIdentities_LinkCallback_EmptyQueryServesRelayPageForImplicit drives a
// link flow for an implicit provider and checks its callback answers the
// browser's fragmentless first request with the relay page — without it, the
// implicit account link could never complete.
func TestMeIdentities_LinkCallback_EmptyQueryServesRelayPageForImplicit(t *testing.T) {
	h := newLinkTestHarness(t)
	h.grantSudoOnSession(t)
	h.q.accountByIDResults[h.linkAccountID] = db.Account{ID: h.linkAccountID, Username: "alice"}
	publicConfig, err := json.Marshal(federationoidc.Config{
		ConfigurationMode: "discovery", TokenAuthMethod: "none", PKCEMethod: "S256", ResponseType: "id_token",
		IssuerURL: h.opTS.URL, ClientID: "test-client", Scopes: []string{"openid", "profile", "email"},
		AllowedDomains: []string{}, UsernameClaim: "preferred_username", DisplayNameClaim: "name",
		EmailClaim: "email", PictureClaim: "picture", RequireVerifiedEmail: true,
		AllowPrivateNetwork: true, SubjectClaim: "sub",
	})
	if err != nil {
		t.Fatal(err)
	}
	h.q.idpBySlug["mockop-public"] = db.UpstreamIdp{
		ID: 99, Slug: "mockop-public", DisplayName: "Public OP", Mode: fedoidc.ModeAutoProvision,
		AllowSignIn: true, Protocol: federationoidc.Protocol, ProviderConfig: publicConfig, SecretStatus: "unconfigured",
	}
	authorizeURL, resp := h.driveLinkBegin(t, "mockop-public", "/me/identities")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("begin status = %d, want 200", resp.StatusCode)
	}
	noFollowResp, err := noFollow().Get(authorizeURL)
	if err != nil {
		t.Fatalf("GET /authorize: %v", err)
	}
	defer noFollowResp.Body.Close()
	loc, err := noFollowResp.Location()
	if err != nil {
		t.Fatal(err)
	}
	fragmentless := *loc
	fragmentless.Fragment = ""
	fragmentless.RawQuery = ""
	relayResp, err := h.client.Get(fragmentless.String())
	if err != nil {
		t.Fatal(err)
	}
	defer relayResp.Body.Close()
	body, _ := io.ReadAll(relayResp.Body)
	if relayResp.StatusCode != http.StatusOK || !strings.Contains(string(body), "location.hash") {
		t.Fatalf("implicit empty link callback: %d %s; want the relay page", relayResp.StatusCode, body)
	}
}

func TestMeIdentities_LinkCallback_UpstreamError(t *testing.T) {
	h := newLinkTestHarness(t)

	q := url.Values{}
	q.Set("error", "access_denied")
	q.Set("error_description", "user denied consent")
	resp := h.hitLinkCallback(t, "mockop", q)
	// Browser-navigated error path now redirects to SPA /error page.
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: want 302, got %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/error?error=upstream_error&ref=") {
		t.Errorf("Location: want /error?error=upstream_error&ref=…, got %q", loc)
	}
	// Audit row carries account_id (we have a session).
	found := false
	for _, ev := range h.q.events {
		if ev.Factor != string(audit.FactorFederationOIDC) || ev.Event != audit.EventFail {
			continue
		}
		var detail map[string]any
		_ = json.Unmarshal(ev.Detail, &detail)
		if detail["reason"] == "upstream_error" {
			if ev.AccountID == nil || *ev.AccountID != h.linkAccountID {
				t.Errorf("audit row account_id: want %d, got %v", h.linkAccountID, ev.AccountID)
			}
			found = true
			break
		}
	}
	if !found {
		t.Errorf("audit: missing upstream_error row; events=%+v", h.q.events)
	}
}

// --- helpers ---------------------------------------------------------------

func toInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	}
	return -1
}

func (*fakeIdentitiesQueries) RevokeOtherSessionsByAccount(context.Context, db.RevokeOtherSessionsByAccountParams) error {
	return nil
}

// TestMeIdentities_Unlink_RemovesInheritedAvatar covers PHB-247: unlinking
// the last identity from a provider removes the avatar inherited from it, and
// an account showing that avatar falls back to none; while another identity
// from the same provider remains, the avatar stays.
func TestMeIdentities_Unlink_RemovesInheritedAvatar(t *testing.T) {
	s, q := newIdentitiesTestServer(t)
	const accountID int32 = 42
	seedIdentity(q, 1, 100, accountID, "google", "Google", "")
	seedIdentity(q, 2, 100, accountID, "google", "Google", "")
	seedIdentity(q, 3, 101, accountID, "github", "GitHub", "")
	q.upstreamAvatars = map[int64]string{100: "upstream:google", 101: "upstream:github"}
	q.avatarSource = pgtype.Text{String: "upstream:google", Valid: true}
	token, sess := issueIdentitiesTestSession(t, s, accountID)
	grantFreshSudo(t, s, accountID, token)
	sess.Data.SudoUntil = time.Now().Add(5 * time.Minute)

	unlink := func(id string) {
		t.Helper()
		r := withRouteParam(identitiesReq(t, sess, http.MethodPost, "/api/prohibitorum/me/identities/"+id+"/unlink", ""), "id", id)
		w := httptest.NewRecorder()
		s.handleMeIdentitiesUnlinkHTTP(w, r)
		if w.Code != http.StatusNoContent {
			t.Fatalf("unlink %s: status %d body %s", id, w.Code, w.Body.String())
		}
	}

	unlink("1")
	if _, kept := q.upstreamAvatars[100]; !kept || len(q.clearedAvatar) != 0 {
		t.Fatalf("avatar removed while another Google identity remains: avatars=%v cleared=%v", q.upstreamAvatars, q.clearedAvatar)
	}
	unlink("2")
	if _, kept := q.upstreamAvatars[100]; kept {
		t.Fatal("Google avatar kept after its last identity was unlinked")
	}
	if len(q.clearedAvatar) != 1 || q.clearedAvatar[0].Source != "none" || q.clearedAvatar[0].AccountID != accountID {
		t.Fatalf("active avatar not cleared: %+v", q.clearedAvatar)
	}
	if _, kept := q.upstreamAvatars[101]; !kept {
		t.Fatal("another provider's avatar was removed")
	}
}
