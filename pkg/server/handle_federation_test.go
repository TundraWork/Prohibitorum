// Package server — handle_federation_test.go
//
// Handler-level tests for the federation login/callback endpoints (Task 7).
//
// Scaffolding decision: copy the modes_test.go / federation_test.go fake
// pattern into this package (tests are easier to read when self-contained).
// We instantiate a real fedoidc.Federator against the mock OP and a memory KV
// — no interface seam on s.federator, matching the brief.
//
// The fake querier here satisfies every interface the handlers chain through:
//   - fedoidc.FederatorQueries (Federator → Resolve → audit insert)
//   - sessstore.SessionQueries (SessionStore.Issue)
//   - audit dbWriter via db.Querier (audit.NewWriter)
//
// We embed db.Querier so the audit writer (which needs the full sqlc surface)
// type-checks. The embedded nil is fine because we override the one method
// (InsertCredentialEvent) that audit actually calls; any other method dispatch
// would NPE and signal a missing method on the fake.

package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/cmd/smoke/mockop"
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

// --- fake querier ---------------------------------------------------------

// fakeFedQueries combines the surfaces the federator + session store + audit
// writer all need. Embedding db.Querier lets it pass to audit.NewWriter (which
// takes db.Querier); we override every method actually invoked by the code
// paths under test. Any unexpected dispatch nil-panics, which is the loudest
// possible signal that the fake is incomplete.
type fakeFedQueries struct {
	db.Querier

	mu sync.Mutex

	// upstream_idp
	idpBySlug  map[string]db.UpstreamIdp
	idpSlugErr error

	// account_identity (auto-provision: ErrNoRows on first lookup)
	identityResult      db.AccountIdentity
	identityErr         error
	identityLookupCalls int

	// account
	accountByIDResults map[int32]db.Account
	accountByUsername  map[string]db.Account
	primaryEmails      map[int32]string
	emailRows          map[int64]db.AccountEmail
	emailPrimary       map[int32]int64
	nextEmailID        int64
	usernameErr        error
	nextAccountID      int32
	insertedAccounts   []db.Account

	// account_identity inserts
	nextIdentityID  int64
	insertIdentitys []db.InsertAccountIdentityParams

	// confirmedIdentityID records the id passed to ConfirmAccountIdentity
	// (0 = never called). Invite redemption auto-confirms the just-inserted
	// identity in-tx via the federation modes layer.
	confirmedIdentityID int64

	// session
	sessions         []db.Session
	sessionInsertErr error

	// audit
	events []db.InsertCredentialEventParams

	// enrollment (populated by handle_invite_federation_test.go via seedEnrollment;
	// declared here so the field lives on the shared fake type).
	enrollmentByToken map[string]db.Enrollment

	// listIDPs is used by fakeFedQueries.ListUpstreamIDPs (see below).
	listIDPs    []db.UpstreamIdp
	listIDPsErr error

	// iconEtags is used by fakeFedQueries.ListEntityIconEtags (see below).
	iconEtags []db.ListEntityIconEtagsRow

	// avatarSources/activeAvatar back the AvatarManager the federation
	// service calls after a callback that resolved an upstream picture.
	avatarSources map[int32]db.ListAvatarSourcesByAccountRow
	activeAvatar  map[int32]string
}

func newFakeFedQueries() *fakeFedQueries {
	return &fakeFedQueries{
		idpBySlug:          map[string]db.UpstreamIdp{},
		identityErr:        pgx.ErrNoRows,
		accountByIDResults: map[int32]db.Account{},
		primaryEmails:      map[int32]string{},
		emailRows:          map[int64]db.AccountEmail{},
		emailPrimary:       map[int32]int64{},
		accountByUsername:  map[string]db.Account{},
		usernameErr:        pgx.ErrNoRows,
		nextAccountID:      100,
		nextIdentityID:     200,
		avatarSources:      map[int32]db.ListAvatarSourcesByAccountRow{},
		activeAvatar:       map[int32]string{},
	}
}

func (f *fakeFedQueries) GetUpstreamIDPBySlug(_ context.Context, slug string) (db.UpstreamIdp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.idpSlugErr != nil {
		return db.UpstreamIdp{}, f.idpSlugErr
	}
	if v, ok := f.idpBySlug[slug]; ok {
		return v, nil
	}
	return db.UpstreamIdp{}, pgx.ErrNoRows
}

func (f *fakeFedQueries) GetUpstreamIDPBySlugAny(ctx context.Context, slug string) (db.UpstreamIdp, error) {
	return f.GetUpstreamIDPBySlug(ctx, slug)
}

func (f *fakeFedQueries) ListAccountIdentitiesByAccount(_ context.Context, _ int32) ([]db.ListAccountIdentitiesByAccountRow, error) {
	return nil, nil
}

func (f *fakeFedQueries) GetAccountIdentityByIssuerSub(_ context.Context, _ db.GetAccountIdentityByIssuerSubParams) (db.AccountIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.identityLookupCalls++
	return f.identityResult, f.identityErr
}

func (f *fakeFedQueries) GetAccountByID(_ context.Context, id int32) (db.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.accountByIDResults[id]; ok {
		return a, nil
	}
	return db.Account{}, pgx.ErrNoRows
}

func (f *fakeFedQueries) GetAccountPrimaryEmail(_ context.Context, id int32) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if primary, ok := f.primaryEmails[id]; ok && primary != "" {
		return primary, nil
	}
	return "", pgx.ErrNoRows
}

// seedPrimary records the account's primary address for views that read it.
func (f *fakeFedQueries) seedPrimary(accountID int32, address string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.primaryEmails[accountID] = address
}

// ----- email write surface (PHB-148 absorption) -----

func (f *fakeFedQueries) GetAccountByIDForUpdate(ctx context.Context, id int32) (db.Account, error) {
	return f.GetAccountByID(ctx, id)
}

func (f *fakeFedQueries) CountAccountEmails(_ context.Context, accountID int32) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, row := range f.emailRows {
		if row.AccountID == accountID {
			n++
		}
	}
	return n, nil
}

func (f *fakeFedQueries) emailRowView(row db.AccountEmail) db.GetAccountEmailByAddressRow {
	return db.GetAccountEmailByAddressRow{
		ID: row.ID, AccountID: row.AccountID, Address: row.Address,
		VerifiedAt: row.VerifiedAt, VerifiedVia: row.VerifiedVia,
		VerifiedByIdpID: row.VerifiedByIdpID, VerifiedByAdminID: row.VerifiedByAdminID,
		CreatedAt: row.CreatedAt, IsPrimary: f.emailPrimary[row.AccountID] == row.ID,
	}
}

func (f *fakeFedQueries) GetAccountEmailByAddress(_ context.Context, arg db.GetAccountEmailByAddressParams) (db.GetAccountEmailByAddressRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, row := range f.emailRows {
		if row.AccountID == arg.AccountID && strings.EqualFold(row.Address, arg.Lower) {
			return f.emailRowView(row), nil
		}
	}
	return db.GetAccountEmailByAddressRow{}, pgx.ErrNoRows
}

func (f *fakeFedQueries) InsertAccountEmail(_ context.Context, arg db.InsertAccountEmailParams) (db.AccountEmail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextEmailID++
	row := db.AccountEmail{ID: f.nextEmailID, AccountID: arg.AccountID, Address: arg.Address, CreatedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}}
	f.emailRows[row.ID] = row
	return row, nil
}

func (f *fakeFedQueries) InsertAccountEmailVerified(_ context.Context, arg db.InsertAccountEmailVerifiedParams) (db.AccountEmail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextEmailID++
	now := pgtype.Timestamptz{Time: time.Now(), Valid: true}
	row := db.AccountEmail{ID: f.nextEmailID, AccountID: arg.AccountID, Address: arg.Address, VerifiedAt: now, VerifiedVia: arg.VerifiedVia, VerifiedByIdpID: arg.VerifiedByIdpID, VerifiedByAdminID: arg.VerifiedByAdminID, CreatedAt: now}
	f.emailRows[row.ID] = row
	return row, nil
}

func (f *fakeFedQueries) MarkAccountEmailVerified(_ context.Context, arg db.MarkAccountEmailVerifiedParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.emailRows[arg.ID]
	if !ok || row.AccountID != arg.AccountID || row.VerifiedAt.Valid {
		return 0, nil
	}
	row.VerifiedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	row.VerifiedVia = arg.VerifiedVia
	row.VerifiedByIdpID = arg.VerifiedByIdpID
	row.VerifiedByAdminID = arg.VerifiedByAdminID
	f.emailRows[arg.ID] = row
	return 1, nil
}

func (f *fakeFedQueries) DeleteAccountEmail(_ context.Context, arg db.DeleteAccountEmailParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.emailRows[arg.ID]
	if !ok || row.AccountID != arg.AccountID {
		return 0, nil
	}
	delete(f.emailRows, arg.ID)
	return 1, nil
}

func (f *fakeFedQueries) GetAccountEmail(_ context.Context, arg db.GetAccountEmailParams) (db.GetAccountEmailRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.emailRows[arg.ID]
	if !ok || row.AccountID != arg.AccountID {
		return db.GetAccountEmailRow{}, pgx.ErrNoRows
	}
	view := f.emailRowView(row)
	return db.GetAccountEmailRow{
		ID: view.ID, AccountID: view.AccountID, Address: view.Address,
		VerifiedAt: view.VerifiedAt, VerifiedVia: view.VerifiedVia,
		VerifiedByIdpID: view.VerifiedByIdpID, VerifiedByAdminID: view.VerifiedByAdminID,
		CreatedAt: view.CreatedAt, IsPrimary: view.IsPrimary,
	}, nil
}

func (f *fakeFedQueries) SetAccountPrimaryEmail(_ context.Context, arg db.SetAccountPrimaryEmailParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.emailPrimary[arg.ID] = arg.PrimaryEmailID.Int64
	return nil
}

func (f *fakeFedQueries) ClearAccountPrimaryEmail(_ context.Context, id int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.emailPrimary, id)
	return nil
}

func (f *fakeFedQueries) PickFallbackPrimary(_ context.Context, arg db.PickFallbackPrimaryParams) (db.PickFallbackPrimaryRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, row := range f.emailRows {
		if row.AccountID == arg.AccountID && row.ID != arg.ID && row.VerifiedAt.Valid {
			return db.PickFallbackPrimaryRow{ID: row.ID, Address: row.Address}, nil
		}
	}
	return db.PickFallbackPrimaryRow{}, pgx.ErrNoRows
}

func (f *fakeFedQueries) CountVerifiedAccountEmailsByAddress(_ context.Context, arg db.CountVerifiedAccountEmailsByAddressParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, row := range f.emailRows {
		if row.AccountID != arg.AccountID && row.VerifiedAt.Valid && strings.EqualFold(row.Address, arg.Lower) {
			n++
		}
	}
	return n, nil
}

func (f *fakeFedQueries) GetAccountByUsername(_ context.Context, u string) (db.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.accountByUsername[u]; ok {
		return a, nil
	}
	return db.Account{}, f.usernameErr
}

func (f *fakeFedQueries) InsertAccount(_ context.Context, arg db.InsertAccountParams) (db.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.nextAccountID
	f.nextAccountID++
	acct := db.Account{
		ID:          id,
		Username:    arg.Username,
		DisplayName: arg.DisplayName,
		Role:        arg.Role,
		Attributes:  arg.Attributes,
		Disabled:    arg.Disabled,
	}
	f.insertedAccounts = append(f.insertedAccounts, acct)
	f.accountByIDResults[id] = acct
	return acct, nil
}

func (f *fakeFedQueries) InsertAccountIdentity(_ context.Context, arg db.InsertAccountIdentityParams) (db.AccountIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.insertIdentitys = append(f.insertIdentitys, arg)
	id := f.nextIdentityID
	f.nextIdentityID++
	return db.AccountIdentity{
		ID:            id,
		AccountID:     arg.AccountID,
		UpstreamIdpID: arg.UpstreamIdpID,
		UpstreamIss:   arg.UpstreamIss,
		UpstreamSub:   arg.UpstreamSub,
		UpstreamEmail: arg.UpstreamEmail,
		UpstreamData:  append([]byte(nil), arg.UpstreamData...),
	}, nil
}

func (f *fakeFedQueries) ConfirmAccountIdentity(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.confirmedIdentityID = id
	return nil
}

func (f *fakeFedQueries) UpdateAccountDisplayName(_ context.Context, _ db.UpdateAccountDisplayNameParams) error {
	return nil
}

func (f *fakeFedQueries) UpdateAccountIdentityVerifiedData(_ context.Context, _ db.UpdateAccountIdentityVerifiedDataParams) error {
	return nil
}

func (f *fakeFedQueries) InsertSession(_ context.Context, arg db.InsertSessionParams) (db.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessionInsertErr != nil {
		return db.Session{}, f.sessionInsertErr
	}
	row := db.Session{
		ID:            arg.ID,
		AccountID:     arg.AccountID,
		AuthTime:      arg.AuthTime,
		Amr:           arg.Amr,
		UpstreamIdpID: arg.UpstreamIdpID,
	}
	f.sessions = append(f.sessions, row)
	return row, nil
}

func (f *fakeFedQueries) RevokeSession(_ context.Context, _ string) error             { return nil }
func (f *fakeFedQueries) RevokeAllSessionsByAccount(_ context.Context, _ int32) error { return nil }

func (f *fakeFedQueries) InsertCredentialEvent(_ context.Context, arg db.InsertCredentialEventParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, arg)
	return nil
}

func (f *fakeFedQueries) ListUpstreamIDPs(_ context.Context) ([]db.UpstreamIdp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listIDPs, f.listIDPsErr
}

func (f *fakeFedQueries) ListEntityIconEtags(_ context.Context, _ string) ([]db.ListEntityIconEtagsRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.iconEtags, nil
}

func (f *fakeFedQueries) ListAvatarSourcesByAccount(_ context.Context, accountID int32) ([]db.ListAvatarSourcesByAccountRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.avatarSources[accountID]
	if !ok {
		return nil, nil
	}
	return []db.ListAvatarSourcesByAccountRow{row}, nil
}

func (f *fakeFedQueries) UpsertAvatarSource(_ context.Context, arg db.UpsertAvatarSourceParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.avatarSources[arg.AccountID] = db.ListAvatarSourcesByAccountRow{Source: arg.Source, Etag: arg.Etag, UpstreamUrl: arg.UpstreamUrl}
	return nil
}

func (f *fakeFedQueries) SetActiveAvatar(_ context.Context, arg db.SetActiveAvatarParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activeAvatar[arg.AccountID] = arg.Source
	return nil
}

// --- harness --------------------------------------------------------------

type fedTestHarness struct {
	t      *testing.T
	op     *mockop.Server
	opTS   *httptest.Server
	idp    db.UpstreamIdp
	q      *fakeFedQueries
	s      *Server
	srvTS  *httptest.Server
	origin string

	// client carries a cookie jar so the federation anti-forgery cookie set at
	// /login (N4) is replayed on the /callback hop, mimicking a real browser.
	// CheckRedirect is disabled so each 302 stays observable.
	client *http.Client

	// linkAccountID / linkToken are populated by newLinkTestHarness (Task 8
	// tests). The plain federation tests in this file leave them zero.
	linkAccountID int32
	linkToken     string
}

// fedTestDEK is a deterministic 32-byte AES-256 key for the test ciphertexts.
var fedTestDEK = bytes.Repeat([]byte{0x22}, 32)

// newFederationTestServer spins up the mock OP, builds a fake querier with a
// single upstream_idp row, constructs a real Federator, and mounts the two
// handlers under a chi router served by httptest.Server. The Server's
// publicOrigin is the test server's URL — so the redirect_uri the federator
// generates matches the callback URL the test will hit.
func newFederationTestServer(t *testing.T) *fedTestHarness {
	t.Helper()

	// 1. Mock OP.
	op, err := mockop.New("")
	if err != nil {
		t.Fatalf("mockop.New: %v", err)
	}
	opTS := httptest.NewServer(op.Routes())
	op.SetBase(opTS.URL)
	t.Cleanup(opTS.Close)
	op.SetClaims("sub-1", "alice@example.com", true, "alice", "Alice Example")
	op.SetAMR([]string{"pwd", "mfa"})

	// 2. Fake querier seeded with one IdP row.
	const idpID int64 = 42
	const keyVersion int32 = 1
	sealed, err := fedoidc.SealProviderSecret(fedTestDEK, []byte("test-secret"), idpID, keyVersion)
	if err != nil {
		t.Fatalf("EncryptClientSecret: %v", err)
	}
	providerConfig, err := json.Marshal(federationoidc.Config{
		ConfigurationMode: "discovery", TokenAuthMethod: "discovery", PKCEMethod: "S256",
		IssuerURL: opTS.URL, ClientID: "test-client", Scopes: []string{"openid", "profile", "email"},
		AllowedDomains: []string{}, UsernameClaim: "preferred_username", DisplayNameClaim: "name",
		EmailClaim: "email", PictureClaim: "picture", RequireVerifiedEmail: true,
		AllowPrivateNetwork: true, SubjectClaim: "sub",
	})
	if err != nil {
		t.Fatal(err)
	}
	idp := db.UpstreamIdp{
		ID:             idpID,
		Slug:           "mockop",
		DisplayName:    "Mock OP",
		SecretEnc:      sealed.Ciphertext,
		SecretNonce:    sealed.Nonce,
		KeyVersion:     pgtype.Int4{Int32: keyVersion, Valid: true},
		Mode:           fedoidc.ModeAutoProvision,
		AllowSignIn:    true,
		Protocol:       federationoidc.Protocol,
		ProviderConfig: providerConfig,
		SecretStatus:   "valid",
	}
	q := newFakeFedQueries()
	q.idpBySlug[idp.Slug] = idp

	// 3. KV + audit + sessionStore.
	kvStore := kv.NewMemoryStore()
	t.Cleanup(func() { _ = kvStore.Close() })
	auditWriter := audit.NewWriter(q)

	cfg := &configx.Config{
		SessionTTL: time.Hour,
	}
	sessionStore := sessstore.NewSessionStore(kvStore, q, cfg.SessionTTL, cfg.SessionTTL)

	fedCfg := configx.FederationConfig{StateTTL: 5 * time.Minute}
	deks := map[int][]byte{1: fedTestDEK}

	// 5. Mount handlers behind a chi router served by httptest.
	s := &Server{
		config:       cfg,
		kvStore:      kvStore,
		sessionStore: sessionStore,
		rateLimiter:  authn.NewRateLimiter(),
		Audit:        auditWriter,
	}
	// The confirm endpoints reach through s.queries via confirmFedQ(); the fake
	// satisfies that narrow surface (GetAccountByID/GetUpstreamIDPBySlug/
	// ConfirmAccountIdentity), so point the override at it.
	s.confirmFedOverride = q
	r := chi.NewRouter()
	r.Get("/api/prohibitorum/auth/federation/{slug}/login", s.handleFederationLoginHTTP)
	r.Get("/api/prohibitorum/auth/federation/{slug}/callback", s.handleFederationCallbackHTTP)
	r.Get("/api/prohibitorum/auth/federation/-/confirm", s.handleFederationConfirmGet)
	r.Post("/api/prohibitorum/auth/federation/-/confirm", s.handleFederationConfirmPost)
	r.Post("/api/prohibitorum/auth/federation/-/confirm/decline", s.handleFederationConfirmDecline)
	srvTS := httptest.NewServer(r)
	t.Cleanup(srvTS.Close)

	// Now we know our own origin — federator can build redirect_uri's that
	// the test http.Client can dial back into.
	s.federationService = newTestFederationService(t, q, kvStore, auditWriter, deks, srvTS.URL, fedCfg.StateTTL)
	cfg.PublicOrigins = []string{srvTS.URL}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return &fedTestHarness{
		t:      t,
		op:     op,
		opTS:   opTS,
		idp:    idp,
		q:      q,
		s:      s,
		srvTS:  srvTS,
		origin: srvTS.URL,
		client: client,
	}
}

type serverSteamAdapter struct{}

func (serverSteamAdapter) Protocol() string {
	return federationsteam.Protocol
}

func (serverSteamAdapter) Begin(_ context.Context, _ fedoidc.Provider, begin fedoidc.BeginContext) (json.RawMessage, fedoidc.NextAction, error) {
	state := json.RawMessage(`{"step":"steam"}`)
	action := fedoidc.NextAction{
		Kind: fedoidc.ActionRedirect,
		URL:  "https://steam.test/openid?state=" + url.QueryEscape(begin.FlowID),
	}
	return state, action, nil
}

func (serverSteamAdapter) Advance(context.Context, fedoidc.Provider, json.RawMessage, fedoidc.ActionInput) (fedoidc.AdvanceResult, error) {
	return fedoidc.AdvanceResult{Identity: &fedoidc.VerifiedIdentity{
		Issuer: federationsteam.Issuer, Subject: "76561198000000000",
		Username: "steam_76561198000000000", DisplayName: "Steam User",
		AMR: []string{"steam"}, AvatarURL: "https://cdn.test/steam-avatar.jpg",
	}}, nil
}

type serverProtocolAdapter struct{ protocol string }

func (a serverProtocolAdapter) Protocol() string { return a.protocol }
func (serverProtocolAdapter) Begin(context.Context, fedoidc.Provider, fedoidc.BeginContext) (json.RawMessage, fedoidc.NextAction, error) {
	return json.RawMessage(`{"step":"test"}`), fedoidc.NextAction{Kind: fedoidc.ActionCollectIdentity}, nil
}
func (serverProtocolAdapter) Advance(context.Context, fedoidc.Provider, json.RawMessage, fedoidc.ActionInput) (fedoidc.AdvanceResult, error) {
	return fedoidc.AdvanceResult{}, nil
}

func TestVRChatProductionRegistryConstructionRegistersAdapter(t *testing.T) {
	registry, err := newFederationRegistry(
		serverProtocolAdapter{protocol: federationoidc.Protocol},
		serverProtocolAdapter{protocol: federationsteam.Protocol},
		serverProtocolAdapter{protocol: "vrchat"},
	)
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := registry.Adapter("vrchat")
	if err != nil || adapter.Protocol() != "vrchat" {
		t.Fatalf("VRChat adapter = %T, %v", adapter, err)
	}
}

type serverAvatarRecorder struct {
	calls    int
	account  int32
	provider fedoidc.Provider
	url      string
}

func (r *serverAvatarRecorder) Refresh(_ context.Context, accountID int32, provider fedoidc.Provider, delivery fedoidc.AvatarDelivery, _ fedoidc.AvatarResolver) {
	r.calls++
	r.account = accountID
	r.provider = provider
	r.url = delivery.URL
}

func newTestFederationService(t *testing.T, q *fakeFedQueries, store kv.Store, writer audit.Writer, deks map[int][]byte, origin string, ttl time.Duration) *fedoidc.Service {
	t.Helper()
	registry := fedoidc.NewRegistry()
	adapter := federationoidc.NewAdapter(fedoidc.NewSecretStore(deks))
	if err := registry.RegisterDefinition(federationoidc.Definition{}); err != nil {
		t.Fatal(err)
	}
	if err := registry.RegisterAdapter(adapter); err != nil {
		t.Fatal(err)
	}
	if err := registry.RegisterDefinition(federationsteam.Definition{}); err != nil {
		t.Fatal(err)
	}
	if err := registry.RegisterAdapter(serverSteamAdapter{}); err != nil {
		t.Fatal(err)
	}
	service := fedoidc.NewService(registry, fedoidc.NewProviderStore(q), store, fedoidc.NewResolver(q, writer, nil), fedoidc.ServiceConfig{StateTTL: ttl, PublicOrigin: origin, Audit: writer})
	service.SetAvatarManager(fedoidc.NewAvatarManager(q))
	return service
}

// noFollow returns an http.Client that captures every 302 instead of chasing it.
// This is the entire driver mechanism — we step manually through login → authorize
// → callback so each hop is observable.
func noFollow() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// driveLogin hits /login and returns (authorizeURL, status).
func (h *fedTestHarness) driveLogin(t *testing.T, slug, returnTo string) (string, *http.Response) {
	t.Helper()
	u := h.srvTS.URL + "/api/prohibitorum/auth/federation/" + slug + "/login"
	if returnTo != "" {
		u += "?return_to=" + url.QueryEscape(returnTo)
	}
	resp, err := h.client.Get(u)
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusFound {
		return "", resp
	}
	return resp.Header.Get("Location"), resp
}

// driveAuthorize hits the upstream /authorize URL (no-follow) and extracts
// (code, state, iss) from the resulting 302 Location.
func driveAuthorize(t *testing.T, authorizeURL string) (code, state, iss string) {
	t.Helper()
	resp, err := noFollow().Get(authorizeURL)
	if err != nil {
		t.Fatalf("GET /authorize: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize: status %d, want 302", resp.StatusCode)
	}
	loc, err := resp.Location()
	if err != nil {
		t.Fatalf("authorize Location: %v", err)
	}
	q := loc.Query()
	return q.Get("code"), q.Get("state"), q.Get("iss")
}

// hitCallback hits /callback with the given params and returns the response.
func (h *fedTestHarness) hitCallback(t *testing.T, slug string, q url.Values) *http.Response {
	t.Helper()
	u := h.srvTS.URL + "/api/prohibitorum/auth/federation/" + slug + "/callback?" + q.Encode()
	resp, err := h.client.Get(u)
	if err != nil {
		t.Fatalf("GET /callback: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// decodeErrBody extracts the auth error envelope from a non-2xx response.
type errBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func decodeErrBody(t *testing.T, resp *http.Response) errBody {
	t.Helper()
	var out errBody
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	return out
}

// --- tests ----------------------------------------------------------------

// driveImplicitLogin seeds a second IdP row configured as a public client on
// an implicit response type (id_token or id_token token) and drives /login →
// /authorize. It returns the redirect Location whose fragment carries the
// response tokens, exactly as a real OP hands it to the browser.
func (h *fedTestHarness) driveImplicitLogin(t *testing.T, slug, responseType string) *url.URL {
	t.Helper()
	publicConfig, err := json.Marshal(federationoidc.Config{
		ConfigurationMode: "discovery", TokenAuthMethod: "none", PKCEMethod: "S256", ResponseType: responseType,
		IssuerURL: h.opTS.URL, ClientID: "test-client", Scopes: []string{"openid", "profile", "email"},
		AllowedDomains: []string{}, UsernameClaim: "preferred_username", DisplayNameClaim: "name",
		EmailClaim: "email", PictureClaim: "picture", RequireVerifiedEmail: true,
		AllowPrivateNetwork: true, SubjectClaim: "sub",
	})
	if err != nil {
		t.Fatal(err)
	}
	h.q.idpBySlug[slug] = db.UpstreamIdp{
		ID: 99, Slug: slug, DisplayName: "Public OP", Mode: fedoidc.ModeAutoProvision,
		AllowSignIn: true, Protocol: federationoidc.Protocol, ProviderConfig: publicConfig, SecretStatus: "unconfigured",
	}
	h.op.SetClaims("pub-sub-1", "pub@example.com", true, "pubuser", "Pub User")
	authorizeURL, resp := h.driveLogin(t, slug, "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login status = %d", resp.StatusCode)
	}
	if !strings.Contains(authorizeURL, "response_type="+responseType) && !strings.Contains(authorizeURL, "response_type="+url.QueryEscape(responseType)) {
		t.Fatalf("authorization URL is not the implicit %s request: %s", responseType, authorizeURL)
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
	if loc.Fragment == "" {
		t.Fatalf("implicit redirect carries no fragment: %s", loc)
	}
	return loc
}

// TestFederationImplicitCallbackRelaysFragment drives a public client's
// implicit login end to end: the fragment-only callback (what the OP's 302
// makes the browser request first) serves the relay page, and the relayed
// id_token+state completes the sign-in without any token endpoint call.
func TestFederationImplicitCallbackRelaysFragment(t *testing.T) {
	h := newFederationTestServer(t)
	loc := h.driveImplicitLogin(t, "mockop-public", "id_token")

	// First hit: fragment stripped, as a real browser's request arrives.
	fragmentless := *loc
	fragmentless.Fragment = ""
	fragmentless.RawQuery = ""
	resp, err := h.client.Get(fragmentless.String())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fragment callback status = %d, want 200 (relay page)", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "location.hash") {
		t.Fatalf("relay page missing its script: %s", body)
	}
	if h.op.TokenCalls() != 0 {
		t.Fatalf("relay page hit the token endpoint %d times", h.op.TokenCalls())
	}

	// Second hit: the relay page's target — fragment params as query.
	fragment, err := url.ParseQuery(loc.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	relayURL := fragmentless.String() + "?" + fragment.Encode()
	resp2, err := h.client.Get(relayURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusFound {
		body2, _ := io.ReadAll(resp2.Body)
		t.Fatalf("relayed callback status = %d, want 302; body=%s", resp2.StatusCode, body2)
	}
	if h.op.TokenCalls() != 0 {
		t.Fatalf("implicit login hit the token endpoint %d times", h.op.TokenCalls())
	}
	if destination := resp2.Header.Get("Location"); !strings.HasPrefix(destination, "/welcome") && destination != "/me" {
		t.Fatalf("relayed callback destination = %q", destination)
	}
}

// TestFederationImplicitTokenCallbackRelaysFragment drives the id_token token
// response the same way: the relayed access_token and id_token complete the
// sign-in with no token endpoint call, and the userinfo endpoint is never
// asked for the identity — the verified id_token stays the only source.
func TestFederationImplicitTokenCallbackRelaysFragment(t *testing.T) {
	h := newFederationTestServer(t)
	// The picture lives only in userinfo, so a stored avatar proves the
	// access token actually reached the deferred userinfo fetch.
	h.op.SetClaims("pub-sub-1", "pub@example.com", true, "pubuser", "Pub User")
	h.op.SetPictureUserInfoOnly(h.op.PictureURL())
	loc := h.driveImplicitLogin(t, "mockop-public", "id_token token")
	fragmentless := *loc
	fragmentless.Fragment = ""
	fragmentless.RawQuery = ""
	resp, err := h.client.Get(fragmentless.String())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fragment callback status = %d, want 200 (relay page)", resp.StatusCode)
	}
	fragment, err := url.ParseQuery(loc.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	if fragment.Get("access_token") == "" {
		t.Fatalf("fragment carries no access_token: %s", loc)
	}
	relayURL := fragmentless.String() + "?" + fragment.Encode()
	resp2, err := h.client.Get(relayURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusFound {
		body2, _ := io.ReadAll(resp2.Body)
		t.Fatalf("relayed callback status = %d, want 302; body=%s", resp2.StatusCode, body2)
	}
	if h.op.TokenCalls() != 0 {
		t.Fatalf("implicit token login hit the token endpoint %d times", h.op.TokenCalls())
	}
	if destination := resp2.Header.Get("Location"); !strings.HasPrefix(destination, "/welcome") && destination != "/me" {
		t.Fatalf("relayed callback destination = %q", destination)
	}
}

// TestFederationImplicitCallbackIgnoresInjectedAccessToken probes the plain
// id_token response with an access_token forged into the relayed query: the
// response type snapshotted at Begin decides which front-channel token the
// callback may carry, so the sign-in completes from the id_token alone and
// userinfo is never asked for the avatar.
func TestFederationImplicitCallbackIgnoresInjectedAccessToken(t *testing.T) {
	h := newFederationTestServer(t)
	h.op.SetClaims("pub-sub-1", "pub@example.com", true, "pubuser", "Pub User")
	h.op.SetPictureUserInfoOnly(h.op.PictureURL())
	loc := h.driveImplicitLogin(t, "mockop-public", "id_token")
	fragment, err := url.ParseQuery(loc.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	if fragment.Get("access_token") != "" {
		t.Fatalf("plain id_token fragment carries an access token: %s", loc)
	}
	fragmentless := *loc
	fragmentless.Fragment = ""
	fragmentless.RawQuery = ""
	fragment.Set("access_token", "injected-access-token")
	relayURL := fragmentless.String() + "?" + fragment.Encode()
	resp, err := h.client.Get(relayURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("relayed callback status = %d, want 302; body=%s", resp.StatusCode, body)
	}
	if destination := resp.Header.Get("Location"); !strings.HasPrefix(destination, "/welcome") && destination != "/me" {
		t.Fatalf("relayed callback destination = %q", destination)
	}
	if got := h.op.UserInfoCalls(); got != 0 {
		t.Fatalf("plain id_token sign-in made %d userinfo calls with an injected access token", got)
	}
	if h.op.TokenCalls() != 0 {
		t.Fatalf("plain id_token sign-in hit the token endpoint %d times", h.op.TokenCalls())
	}
}

// TestFederationCallbackRelayPage pins the relay page's headers and that its
// empty-fragment fallback ends on the error page instead of relaying again.
// Only an implicit provider's callback serves the relay page; the code-flow
// provider answers the empty query directly.
func TestFederationCallbackRelayPage(t *testing.T) {
	h := newFederationTestServer(t)
	loc := h.driveImplicitLogin(t, "mockop-public", "id_token")
	fragmentless := *loc
	fragmentless.Fragment = ""
	resp, err := h.client.Get(fragmentless.String())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("empty callback status = %d, want 200 (relay page)", resp.StatusCode)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'sha256-") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("relay page CSP = %q", csp)
	}
	if resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("relay page headers = %v", resp.Header)
	}

	q := url.Values{}
	q.Set("relay", "empty")
	fallback := h.hitCallback(t, "mockop-public", q)
	if fallback.StatusCode != http.StatusFound || !strings.HasPrefix(fallback.Header.Get("Location"), "/error?error=federation_state_invalid&ref=") {
		t.Fatalf("empty relay: status %d, Location %q", fallback.StatusCode, fallback.Header.Get("Location"))
	}
	for _, ev := range h.q.events {
		if ev.Event == audit.EventFail {
			t.Errorf("unexpected fail audit row on empty relay: %+v", ev)
		}
	}
}

// TestFederationCallbackRelayPageOnlyForImplicit pins the provider gate: a
// code-flow provider and a Steam provider answer the empty-query callback
// with the state-invalid redirect, as they did before the relay page existed —
// only an implicit response type needs the fragment relayed into the query.
func TestFederationCallbackRelayPageOnlyForImplicit(t *testing.T) {
	h := newFederationTestServer(t)
	steam := seedSteamProvider(t, h)
	for _, slug := range []string{"mockop", steam.Slug} {
		resp, err := h.client.Get(h.srvTS.URL + "/api/prohibitorum/auth/federation/" + slug + "/callback")
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "/error?error=federation_state_invalid&ref=") {
			t.Fatalf("%s empty callback: status %d, Location %q; want the state-invalid redirect, not the relay page", slug, resp.StatusCode, resp.Header.Get("Location"))
		}
		_ = resp.Body.Close()
	}
}

// TestFederationCallbackRelayPageSkipsDisabledProvider pins the fail-closed
// arm of the gate: a disabled provider — even one set to an implicit
// response — answers the empty-query callback with the state-invalid
// redirect, so disabling a provider also stops serving its relay page.
func TestFederationCallbackRelayPageSkipsDisabledProvider(t *testing.T) {
	h := newFederationTestServer(t)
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
		Disabled: true,
	}
	resp, err := h.client.Get(h.srvTS.URL + "/api/prohibitorum/auth/federation/mockop-public/callback")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "/error?error=federation_state_invalid&ref=") {
		t.Fatalf("disabled implicit provider empty callback: status %d, Location %q; want the state-invalid redirect, not the relay page", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestFederationLogin_RedirectsToUpstream(t *testing.T) {
	h := newFederationTestServer(t)

	loc, resp := h.driveLogin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: want 302, got %d", resp.StatusCode)
	}
	if !strings.HasPrefix(loc, h.opTS.URL+"/authorize") {
		t.Errorf("Location: want prefix %q, got %q", h.opTS.URL+"/authorize", loc)
	}
	// state must round-trip into KV under LoginKey.
	u, _ := url.Parse(loc)
	state := u.Query().Get("state")
	if state == "" {
		t.Fatal("state missing from authorize URL")
	}
	if _, err := h.s.kvStore.Get(context.Background(), fedoidc.FlowKey(state)); err != nil {
		t.Errorf("state not stashed under LoginKey: %v", err)
	}
}

func TestFederationOIDCStateRetainsSecurityBindings(t *testing.T) {
	h := newFederationTestServer(t)
	loc, resp := h.driveLogin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", resp.StatusCode)
	}
	authorizeURL, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	stateToken := authorizeURL.Query().Get("state")
	raw, err := h.s.kvStore.Get(context.Background(), fedoidc.FlowKey(stateToken))
	if err != nil {
		t.Fatal(err)
	}
	state, err := fedoidc.DecodeFlowState(raw)
	if err != nil {
		t.Fatal(err)
	}
	var private struct {
		CallbackURL  string `json:"callbackUrl"`
		ExpectedIss  string `json:"expectedIssuer"`
		TokenURL     string `json:"tokenEndpoint"`
		Nonce        string `json:"nonce"`
		CodeVerifier string `json:"codeVerifier"`
	}
	if err := json.Unmarshal(state.AdapterState, &private); err != nil {
		t.Fatal(err)
	}
	challengeDigest := sha256.Sum256([]byte(private.CodeVerifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(challengeDigest[:])
	if private.CallbackURL != h.srvTS.URL+"/api/prohibitorum/auth/federation/mockop/callback" ||
		private.ExpectedIss != h.opTS.URL || private.TokenURL != h.opTS.URL+"/token" ||
		private.Nonce == "" || private.Nonce != authorizeURL.Query().Get("nonce") ||
		private.CodeVerifier == "" || wantChallenge != authorizeURL.Query().Get("code_challenge") {
		t.Fatalf("OIDC private state/action mismatch: state=%+v authorize=%v", private, authorizeURL.Query())
	}
	var browserToken string
	for _, cookie := range resp.Cookies() {
		if cookie.Name == sessstore.FedStateCookieName {
			browserToken = cookie.Value
			break
		}
	}
	if !fedoidc.BrowserBindingOK(state.BrowserDigest, browserToken) ||
		state.CurrentAction.Kind != fedoidc.ActionRedirect || state.CurrentAction.URL != loc {
		t.Fatalf("browser/action binding mismatch: state=%+v cookieSet=%v", state, browserToken != "")
	}
}

func TestFederationLogin_InvalidReturnTo(t *testing.T) {
	h := newFederationTestServer(t)

	_, resp := h.driveLogin(t, "mockop", "https://evil.example.com/")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: want 302, got %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/error?error=invalid_return_to&ref=") {
		t.Errorf("Location: want /error?error=invalid_return_to&ref=…, got %q", loc)
	}
}

func TestFederationLogin_EmptyReturnToDefaultsToSlash(t *testing.T) {
	h := newFederationTestServer(t)

	loc, resp := h.driveLogin(t, "mockop", "")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: want 302, got %d (Location=%s)", resp.StatusCode, loc)
	}
	u, _ := url.Parse(loc)
	state := u.Query().Get("state")
	blob, err := h.s.kvStore.Get(context.Background(), fedoidc.FlowKey(state))
	if err != nil {
		t.Fatalf("state not in KV: %v", err)
	}
	fs, err := fedoidc.DecodeFlowState(blob)
	if err != nil {
		t.Fatalf("DecodeFedState: %v", err)
	}
	if fs.ReturnTo != "/" {
		t.Errorf("ReturnTo: want %q, got %q", "/", fs.ReturnTo)
	}
}

// The login page's "keep me signed in" reaches the flow state only through
// the literal remember=true query parameter.
func TestFederationLogin_RememberQueryReachesFlowState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  bool
	}{
		{"absent", "", false},
		{"true", "&remember=true", true},
		{"other value", "&remember=1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFederationTestServer(t)
			u := h.srvTS.URL + "/api/prohibitorum/auth/federation/mockop/login?return_to=%2Fme" + tc.query
			resp, err := h.client.Get(u)
			if err != nil {
				t.Fatalf("GET %s: %v", u, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusFound {
				t.Fatalf("status: want 302, got %d", resp.StatusCode)
			}
			authorizeURL, err := url.Parse(resp.Header.Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			blob, err := h.s.kvStore.Get(context.Background(), fedoidc.FlowKey(authorizeURL.Query().Get("state")))
			if err != nil {
				t.Fatalf("state not in KV: %v", err)
			}
			fs, err := fedoidc.DecodeFlowState(blob)
			if err != nil {
				t.Fatalf("DecodeFlowState: %v", err)
			}
			if fs.Remember != tc.want {
				t.Errorf("FlowState.Remember = %v, want %v", fs.Remember, tc.want)
			}
		})
	}
}

func TestFederationLogin_UnknownSlugReturnsStateInvalid(t *testing.T) {
	h := newFederationTestServer(t)

	_, resp := h.driveLogin(t, "no-such-idp", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: want 302, got %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/error?error=federation_state_invalid&ref=") {
		t.Errorf("Location: want /error?error=federation_state_invalid&ref=…, got %q", loc)
	}
}

func TestFederationLogin_LookupFailureReturnsStateInvalid(t *testing.T) {
	h := newFederationTestServer(t)
	h.q.idpSlugErr = errors.New("database unavailable")

	_, resp := h.driveLogin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: want 302, got %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/error?error=federation_state_invalid&ref=") {
		t.Fatalf("Location = %q, want opaque federation_state_invalid redirect", loc)
	}
	if strings.Contains(loc, "server_error") {
		t.Fatalf("Location exposed provider-store failure as server_error: %q", loc)
	}
}

// seedConfirmedIdentity makes the harness's upstream subject ("sub-1") resolve
// to an EXISTING, confirmed local account — exercising the re-login path that
// issues a durable session immediately (Confirmed=true). Without this, a fresh
// auto-provision yields Confirmed=false and the callback parks the user on
// /welcome (see TestFederationCallback_UnconfirmedRedirectsToWelcome).
func seedSteamProvider(t *testing.T, h *fedTestHarness) db.UpstreamIdp {
	t.Helper()
	const providerID int64 = 99
	sealed, err := fedoidc.SealProviderSecret(fedTestDEK, []byte("steam-api-key"), providerID, 1)
	if err != nil {
		t.Fatal(err)
	}
	provider := db.UpstreamIdp{
		ID: providerID, Slug: "steam", DisplayName: "Steam",
		Protocol: federationsteam.Protocol, Mode: fedoidc.ModeAutoProvision, AllowSignIn: true,
		SecretEnc: sealed.Ciphertext, SecretNonce: sealed.Nonce,
		KeyVersion:     pgtype.Int4{Int32: 1, Valid: true},
		ProviderConfig: []byte(`{}`), SecretStatus: "valid",
	}
	h.q.idpBySlug[provider.Slug] = provider
	return provider
}

func seedConfirmedIdentity(h *fedTestHarness) {
	const acctID int32 = 777
	h.q.accountByIDResults[acctID] = db.Account{
		ID: acctID, Username: "alice", DisplayName: "Alice Example",
	}
	h.q.identityErr = nil
	h.q.identityResult = db.AccountIdentity{
		ID:            555,
		AccountID:     acctID,
		UpstreamIdpID: h.idp.ID,
		UpstreamIss:   h.opTS.URL,
		UpstreamSub:   "sub-1",
		ConfirmedAt:   pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
}

func TestFederationCallback_HappyPath(t *testing.T) {
	h := newFederationTestServer(t)
	seedConfirmedIdentity(h)

	loc, resp := h.driveLogin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login status: want 302, got %d", resp.StatusCode)
	}
	code, state, iss := driveAuthorize(t, loc)

	q := url.Values{}
	q.Set("code", code)
	q.Set("state", state)
	q.Set("iss", iss)
	resp = h.hitCallback(t, "mockop", q)

	if resp.StatusCode != http.StatusFound {
		body, _ := readAll(resp.Body)
		t.Fatalf("callback: want 302, got %d (body=%s)", resp.StatusCode, body)
	}

	if got := resp.Header.Get("Location"); got != "/me" {
		t.Errorf("Location: want /me, got %q", got)
	}

	// Session cookie should be set.
	var sessCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if isSessionCookie(c) {
			sessCookie = c
			break
		}
	}
	if sessCookie == nil {
		t.Fatal("session cookie not set")
	}
	if sessCookie.Value == "" {
		t.Fatal("session cookie value empty")
	}

	// Re-login of a confirmed identity inserts NOTHING (no account, no identity);
	// it issues a session directly.
	if len(h.q.insertedAccounts) != 0 {
		t.Errorf("accounts inserted: want 0 (re-login), got %d", len(h.q.insertedAccounts))
	}
	if len(h.q.insertIdentitys) != 0 {
		t.Errorf("identities inserted: want 0 (re-login), got %d", len(h.q.insertIdentitys))
	}
	if len(h.q.sessions) != 1 {
		t.Errorf("sessions inserted: want 1, got %d", len(h.q.sessions))
	}
	// AMR pass-through: upstream sent [pwd mfa].
	if len(h.q.sessions) > 0 {
		amr := h.q.sessions[0].Amr
		if len(amr) != 2 || amr[0] != "pwd" || amr[1] != "mfa" {
			t.Errorf("session amr: want [pwd mfa], got %v", amr)
		}
	}
}

func TestFederationCallback_DisabledExistingAccountRejectsWithoutSession(t *testing.T) {
	h := newFederationTestServer(t)
	seedConfirmedIdentity(h)
	account := h.q.accountByIDResults[777]
	account.Disabled = true
	h.q.accountByIDResults[777] = account

	loc, resp := h.driveLogin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login status = %d, want 302", resp.StatusCode)
	}
	code, state, iss := driveAuthorize(t, loc)
	q := url.Values{}
	q.Set("code", code)
	q.Set("state", state)
	q.Set("iss", iss)
	resp = h.hitCallback(t, "mockop", q)

	if resp.StatusCode != http.StatusFound ||
		!strings.HasPrefix(resp.Header.Get("Location"), "/error?error=bad_credentials&ref=") {
		t.Fatalf("callback status/location = %d %q, want bad_credentials redirect", resp.StatusCode, resp.Header.Get("Location"))
	}
	if len(h.q.sessions) != 0 {
		t.Fatalf("disabled account inserted %d sessions", len(h.q.sessions))
	}
	var disabledAudit bool
	for _, event := range h.q.events {
		if event.Event != audit.EventFail {
			continue
		}
		var detail map[string]any
		if err := json.Unmarshal(event.Detail, &detail); err != nil {
			t.Fatal(err)
		}
		if detail["reason"] == "account_disabled" {
			disabledAudit = true
			break
		}
	}
	if !disabledAudit {
		t.Fatal("disabled-account failure audit missing")
	}
}

func TestFederationCallback_AllowsMissingAuthorizationResponseIssuer(t *testing.T) {
	h := newFederationTestServer(t)
	seedConfirmedIdentity(h)
	loc, resp := h.driveLogin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login status = %d, want 302", resp.StatusCode)
	}
	code, state, _ := driveAuthorize(t, loc)
	q := url.Values{}
	q.Set("code", code)
	q.Set("state", state)

	resp = h.hitCallback(t, "mockop", q)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/me" {
		t.Fatalf("callback status/location = %d %q, want 302 /me", resp.StatusCode, resp.Header.Get("Location"))
	}
	if len(h.q.sessions) != 1 {
		t.Fatalf("sessions inserted = %d, want 1", len(h.q.sessions))
	}
}

// TestFederationCallback_PersistsUpstreamIdpID guards H1-sch: the federation
// callback must stamp the upstream IdP's id onto the session row so the OIDC
// OP can later surface a "federated" discriminator in id_token claims.
func TestFederationCallback_PersistsUpstreamIdpID(t *testing.T) {
	h := newFederationTestServer(t)
	seedConfirmedIdentity(h)

	loc, resp := h.driveLogin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login: want 302, got %d", resp.StatusCode)
	}
	code, state, iss := driveAuthorize(t, loc)
	q := url.Values{}
	q.Set("code", code)
	q.Set("state", state)
	q.Set("iss", iss)
	resp = h.hitCallback(t, "mockop", q)

	if resp.StatusCode != http.StatusFound {
		body, _ := readAll(resp.Body)
		t.Fatalf("callback: want 302, got %d (body=%s)", resp.StatusCode, body)
	}
	if len(h.q.sessions) != 1 {
		t.Fatalf("sessions inserted: want 1, got %d", len(h.q.sessions))
	}
	got := h.q.sessions[0].UpstreamIdpID
	if got == nil {
		t.Fatalf("session.UpstreamIdpID: want non-nil, got nil")
	}
	if *got != h.idp.ID {
		t.Errorf("session.UpstreamIdpID: want %d, got %d", h.idp.ID, *got)
	}
}

func TestFederationCallback_BackfillsAMRWhenUpstreamOmits(t *testing.T) {
	h := newFederationTestServer(t)
	seedConfirmedIdentity(h)
	// Upstream omits the amr claim entirely. The handler must backfill
	// ["federated"] (RFC 8176) so the session row's amr is non-empty —
	// otherwise pkg/session.Issue would reject and surface a 500.
	h.op.SetAMR(nil)

	loc, resp := h.driveLogin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login: want 302, got %d", resp.StatusCode)
	}
	code, state, iss := driveAuthorize(t, loc)

	q := url.Values{}
	q.Set("code", code)
	q.Set("state", state)
	q.Set("iss", iss)
	resp = h.hitCallback(t, "mockop", q)

	if resp.StatusCode != http.StatusFound {
		body, _ := readAll(resp.Body)
		t.Fatalf("callback: want 302 (no 500), got %d (body=%s)", resp.StatusCode, body)
	}

	// Session cookie must be set.
	var sessCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if isSessionCookie(c) {
			sessCookie = c
			break
		}
	}
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatal("session cookie not set")
	}

	// Session row's amr must be exactly ["federated"].
	if len(h.q.sessions) != 1 {
		t.Fatalf("sessions inserted: want 1, got %d", len(h.q.sessions))
	}
	amr := h.q.sessions[0].Amr
	if len(amr) != 1 || amr[0] != "federated" {
		t.Errorf("session amr: want [federated], got %v", amr)
	}
}

func TestFederationCallback_UpstreamError(t *testing.T) {
	h := newFederationTestServer(t)

	q := url.Values{}
	q.Set("error", "access_denied")
	q.Set("error_description", "user denied consent")
	q.Set("state", "anything")
	q.Set("code", "")
	resp := h.hitCallback(t, "mockop", q)

	// Browser-navigated error path now redirects to SPA /error page.
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: want 302, got %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/error?error=upstream_error&ref=") {
		t.Errorf("Location: want /error?error=upstream_error&ref=…, got %q", loc)
	}

	// Audit row emitted with reason=upstream_error.
	if len(h.q.events) == 0 {
		t.Fatal("no audit event recorded")
	}
	ev := h.q.events[len(h.q.events)-1]
	if ev.Factor != string(audit.FactorFederationOIDC) || ev.Event != audit.EventFail {
		t.Errorf("audit factor/event: got %s/%s", ev.Factor, ev.Event)
	}
	var detail map[string]any
	if err := json.Unmarshal(ev.Detail, &detail); err != nil {
		t.Fatalf("decode audit detail: %v", err)
	}
	if detail["reason"] != "upstream_error" {
		t.Errorf("audit reason: got %v", detail["reason"])
	}
	if detail["upstream_code"] != "access_denied" {
		t.Errorf("audit upstream_code: got %v", detail["upstream_code"])
	}
}

// Anyone can request the callback with error= set: the row keeps the
// provider's code, bounded, and never the free-text description.
func TestFederationCallback_UpstreamErrorKeepsDescriptionOutOfAudit(t *testing.T) {
	h := newFederationTestServer(t)
	q := url.Values{}
	q.Set("error", strings.Repeat("e", 8192))
	q.Set("error_description", strings.Repeat("call +1-555-0100 ", 4096))
	h.hitCallback(t, "mockop", q)

	if len(h.q.events) == 0 {
		t.Fatal("no audit event recorded")
	}
	ev := h.q.events[len(h.q.events)-1]
	var detail map[string]any
	if err := json.Unmarshal(ev.Detail, &detail); err != nil {
		t.Fatalf("decode audit detail: %v", err)
	}
	if _, ok := detail["upstream_description"]; ok {
		t.Errorf("audit detail kept the upstream description")
	}
	if code, _ := detail["upstream_code"].(string); len(code) > 1024 {
		t.Errorf("audit upstream_code is %d bytes", len(code))
	}
}

func TestFederationCallback_InvalidAuthorizationCodeIsStateInvalid(t *testing.T) {
	h := newFederationTestServer(t)
	loc, resp := h.driveLogin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login status = %d, want 302", resp.StatusCode)
	}
	authorizeURL, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	state := authorizeURL.Query().Get("state")

	q := url.Values{}
	q.Set("code", "not-issued-by-the-op")
	q.Set("state", state)
	resp = h.hitCallback(t, "mockop", q)

	if resp.StatusCode != http.StatusFound {
		t.Fatalf("callback status = %d, want 302", resp.StatusCode)
	}
	if got := resp.Header.Get("Location"); !strings.HasPrefix(got, "/error?error=federation_state_invalid&ref=") {
		t.Fatalf("Location = %q, want federation_state_invalid redirect", got)
	}
	// The code exchange failed, so the state, nonce and verifier are spent:
	// the same state cannot be presented again (PHB-279).
	if _, err := h.s.kvStore.Get(context.Background(), fedoidc.FlowKey(state)); !errors.Is(err, kv.ErrKeyNotFound) {
		t.Fatalf("failed callback left the flow usable: %v", err)
	}
}

func TestFederationCallback_MissingStateOrCode(t *testing.T) {
	h := newFederationTestServer(t)

	q := url.Values{}
	q.Set("state", "")
	q.Set("code", "abc")
	resp := h.hitCallback(t, "mockop", q)

	// Browser-navigated error path now redirects to SPA /error page.
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status: want 302, got %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/error?error=federation_state_invalid&ref=") {
		t.Errorf("Location: want /error?error=federation_state_invalid&ref=…, got %q", loc)
	}
	// No audit row — stray browser hits must not flood the log.
	for _, ev := range h.q.events {
		if ev.Event == audit.EventFail {
			t.Errorf("unexpected fail audit row on missing-state/code: %+v", ev)
		}
	}
}

func TestFederationCallback_EmailNotVerifiedRejected(t *testing.T) {
	h := newFederationTestServer(t)
	// Upstream returns email_verified=false; require_verified_email=true → /error redirect.
	h.op.SetClaims("sub-1", "alice@example.com", false, "alice", "Alice Example")

	loc, resp := h.driveLogin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login: want 302, got %d", resp.StatusCode)
	}
	code, state, iss := driveAuthorize(t, loc)
	q := url.Values{}
	q.Set("code", code)
	q.Set("state", state)
	q.Set("iss", iss)
	resp = h.hitCallback(t, "mockop", q)

	// Browser-navigated error path now redirects to SPA /error page.
	if resp.StatusCode != http.StatusFound {
		body, _ := readAll(resp.Body)
		t.Fatalf("status: want 302, got %d (body=%s)", resp.StatusCode, body)
	}
	callbackLoc := resp.Header.Get("Location")
	if !strings.HasPrefix(callbackLoc, "/error?error=email_not_verified&ref=") {
		t.Errorf("Location: want /error?error=email_not_verified&ref=…, got %q", callbackLoc)
	}
	if len(h.q.sessions) != 0 {
		t.Errorf("sessions: want 0 on email-not-verified rejection, got %d", len(h.q.sessions))
	}
}

func TestFederationCallback_UsernameCollision(t *testing.T) {
	h := newFederationTestServer(t)
	// Pre-seed a local account with the same username the upstream returns.
	// The federator's auto_provision mode looks up by username before insert
	// and bails on a collision.
	h.q.accountByUsername["alice"] = db.Account{
		ID: 999, Username: "alice", DisplayName: "Local Alice",
	}
	h.q.usernameErr = nil

	loc, resp := h.driveLogin(t, "mockop", "/me")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login: want 302, got %d", resp.StatusCode)
	}
	code, state, iss := driveAuthorize(t, loc)
	q := url.Values{}
	q.Set("code", code)
	q.Set("state", state)
	q.Set("iss", iss)
	resp = h.hitCallback(t, "mockop", q)

	// Browser-navigated error path now redirects to SPA /error page.
	if resp.StatusCode != http.StatusFound {
		body, _ := readAll(resp.Body)
		t.Fatalf("status: want 302, got %d (body=%s)", resp.StatusCode, body)
	}
	callbackLoc := resp.Header.Get("Location")
	if !strings.HasPrefix(callbackLoc, "/error?error=username_collision&ref=") {
		t.Errorf("Location: want /error?error=username_collision&ref=…, got %q", callbackLoc)
	}
}

func TestValidateFederationReturnTo(t *testing.T) {
	s := &Server{}
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "/", false},
		{"/", "/", false},
		{"/me", "/me", false},
		{"/me/identities?ok=1", "/me/identities?ok=1", false},
		{"//evil.example.com", "", true},
		{"https://evil.example.com/", "", true},
		{"http://evil.example.com/", "", true},
		{"javascript:alert(1)", "", true},
		{"evil", "", true},
		// Normalization: the returned path is built from parsed components, not
		// returned verbatim — raw whitespace in the path is percent-encoded.
		{"/path with space", "/path%20with%20space", false},
	}
	for _, c := range cases {
		got, err := s.validateFederationReturnTo(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("validateFederationReturnTo(%q): want error, got %q", c.in, got)
				continue
			}
			if ae := authn.AsAuthError(err); ae == nil || ae.Code != "invalid_return_to" {
				t.Errorf("validateFederationReturnTo(%q): want invalid_return_to, got %v", c.in, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("validateFederationReturnTo(%q): unexpected error %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("validateFederationReturnTo(%q): want %q, got %q", c.in, c.want, got)
		}
	}
}

// --- handleListFederationProvidersHTTP tests ----------------------------------

// newListFedServer builds a minimal Server with a fakeFedQueries whose
// ListUpstreamIDPs is pre-configured. No federator, KV, or session store
// needed — the list handler only calls listFedQ().
func newListFedServer(q *fakeFedQueries) *Server {
	return &Server{
		listFedOverride: q,
	}
}

func TestListFederationProviders_TwoIDPs(t *testing.T) {
	q := newFakeFedQueries()
	q.listIDPs = []db.UpstreamIdp{
		{Slug: "google", DisplayName: "Google"},
		{Slug: "github", DisplayName: "GitHub"},
	}

	s := newListFedServer(q)
	req := httptest.NewRequest(http.MethodGet, "/api/prohibitorum/auth/federation", nil)
	w := httptest.NewRecorder()
	s.handleListFederationProvidersHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: want 200, got %d", resp.StatusCode)
	}

	var out []contract.FederationProvider
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("providers: want 2, got %d", len(out))
	}
	// Verify slug + displayName pass through correctly.
	for _, want := range []struct{ slug, name string }{
		{"google", "Google"},
		{"github", "GitHub"},
	} {
		found := false
		for _, p := range out {
			if p.Slug == want.slug && p.DisplayName == want.name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("provider {%s %s} not found in %+v", want.slug, want.name, out)
		}
	}
}

func TestListFederationProviders_IncludesInviteOnly(t *testing.T) {
	// invite_only IdPs appear as sign-in buttons like every other mode: bound
	// users sign in through them directly, and unknown identities are rejected
	// at resolve time (no_account_invite_only). Only disabled rows are hidden
	// (ListUpstreamIDPs already filters those).
	q := newFakeFedQueries()
	q.listIDPs = []db.UpstreamIdp{
		{Slug: "google", DisplayName: "Google", Mode: fedoidc.ModeAutoProvision},
		{Slug: "okta", DisplayName: "Okta", Mode: fedoidc.ModeLinkOnly},
		{Slug: "invite", DisplayName: "Invite Co", Mode: fedoidc.ModeInviteOnly},
	}

	s := newListFedServer(q)
	req := httptest.NewRequest(http.MethodGet, "/api/prohibitorum/auth/federation", nil)
	w := httptest.NewRecorder()
	s.handleListFederationProvidersHTTP(w, req)

	var out []contract.FederationProvider
	if err := json.NewDecoder(w.Result().Body).Decode(&out); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(out) != 3 {
		t.Fatalf("providers: want 3 (all modes), got %d: %+v", len(out), out)
	}
	var inviteListed bool
	for _, p := range out {
		if p.Slug == "invite" {
			inviteListed = true
		}
	}
	if !inviteListed {
		t.Errorf("invite_only IdP must appear as a sign-in button: %+v", out)
	}
}

func TestListFederationProviders_ZeroIDPs(t *testing.T) {
	q := newFakeFedQueries()
	// listIDPs is nil by default; handler must emit [] not null.

	s := newListFedServer(q)
	req := httptest.NewRequest(http.MethodGet, "/api/prohibitorum/auth/federation", nil)
	w := httptest.NewRecorder()
	s.handleListFederationProvidersHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: want 200, got %d", resp.StatusCode)
	}

	rawBody, _ := io.ReadAll(resp.Body)
	// Trim trailing newline added by json.Encoder.
	trimmed := strings.TrimSpace(string(rawBody))
	if trimmed != "[]" {
		t.Errorf("body: want %q, got %q (must be [] not null)", "[]", trimmed)
	}

	// Also verify the decoded slice has length 0 (not nil-decoded).
	var out []contract.FederationProvider
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(out) != 0 {
		t.Errorf("providers: want 0, got %d", len(out))
	}
}

func TestListFederationProviders_QueryError(t *testing.T) {
	q := newFakeFedQueries()
	q.listIDPsErr = fmt.Errorf("db unavailable")

	s := newListFedServer(q)
	req := httptest.NewRequest(http.MethodGet, "/api/prohibitorum/auth/federation", nil)
	w := httptest.NewRecorder()
	s.handleListFederationProvidersHTTP(w, req)

	resp := w.Result()
	// writeAuthErr maps a plain fmt.Errorf (non-*authn.AuthError) to 500.
	if resp.StatusCode != http.StatusInternalServerError {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status: want 500, got %d (body=%s)", resp.StatusCode, body)
	}
}

func TestListFederationProviders_IconURL(t *testing.T) {
	q := newFakeFedQueries()
	q.listIDPs = []db.UpstreamIdp{
		{Slug: "google", DisplayName: "Google"},
		{Slug: "github", DisplayName: "GitHub"},
	}
	// Only google has an icon etag.
	q.iconEtags = []db.ListEntityIconEtagsRow{
		{OwnerID: "google", Etag: "abc12345"},
	}

	s := newListFedServer(q)
	req := httptest.NewRequest(http.MethodGet, "/api/prohibitorum/auth/federation", nil)
	w := httptest.NewRecorder()
	s.handleListFederationProvidersHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: want 200, got %d", resp.StatusCode)
	}

	var out []contract.FederationProvider
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("providers: want 2, got %d", len(out))
	}

	for _, p := range out {
		switch p.Slug {
		case "google":
			if p.IconURL == nil {
				t.Errorf("google: IconURL should be non-nil (icon exists)")
			} else if !strings.Contains(*p.IconURL, "/icon/upstream_idp/google") {
				t.Errorf("google: IconURL %q does not contain expected path", *p.IconURL)
			} else if !strings.Contains(*p.IconURL, "?v=abc12345") {
				t.Errorf("google: IconURL %q does not contain expected cache-bust param ?v=abc12345", *p.IconURL)
			}
		case "github":
			if p.IconURL != nil {
				t.Errorf("github: IconURL should be nil (no icon), got %q", *p.IconURL)
			}
		default:
			t.Errorf("unexpected provider slug %q", p.Slug)
		}
	}
}

// --- shared utilities ------------------------------------------------------

// readAll is a thin alias used by failure-path messages.
func readAll(r io.Reader) ([]byte, error) { return io.ReadAll(r) }

func (*fakeFedQueries) RevokeOtherSessionsByAccount(context.Context, db.RevokeOtherSessionsByAccountParams) error {
	return nil
}
