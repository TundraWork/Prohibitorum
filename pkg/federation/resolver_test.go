package federation_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	acctpkg "prohibitorum/pkg/account"
	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/db"
	federationoidc "prohibitorum/pkg/federation"
)

// fakeModesQueries is the test-only subset of db.Querier the mode
// policies touch. We do NOT embed db.Querier — modes.go uses the narrow
// ModesQueries interface, so the fake only needs those seven methods.
// If a future change to modes.go reaches for a query we didn't fake,
// the compiler will surface it the moment we update the interface.
type identityLookup struct {
	identity db.AccountIdentity
	err      error
}

type fakeModesQueries struct {
	mu sync.Mutex

	identityResult   db.AccountIdentity
	identityErr      error
	identitySequence []identityLookup
	identityCalls    int

	accountByIDResults map[int32]db.Account
	accountByIDErr     error

	accountByUsername    map[string]db.Account
	accountByUsernameErr error // override for "not found" tests, etc.

	nextAccountID    int32
	insertedAccount  db.InsertAccountParams
	insertedAccounts []db.Account
	insertAccountErr error

	nextIdentityID    int64
	insertedIdentity  db.InsertAccountIdentityParams
	insertIdentityErr error

	// confirmedIdentityID records the id passed to the most recent
	// ConfirmAccountIdentity call (0 = never called). Invite redemption
	// auto-confirms in-tx; happy-path tests assert this matches the
	// just-inserted identity id.
	confirmedIdentityID int64
	confirmIdentityErr  error

	displayNameCalls  []db.UpdateAccountDisplayNameParams
	identityDataCalls []db.UpdateAccountIdentityVerifiedDataParams
	identityUpdateErr error

	// account_email state (PHB-148 absorption): rows by id, primary pointer
	// per account, next email id, and the addresses absorbed from upstreams.
	emailRows         map[int64]db.AccountEmail
	emailPrimary      map[int32]int64
	nextEmailID       int64
	absorbedAddresses []string
	// Enrollment state for invite_only tests. consumeEnrollmentResult is
	// returned on every ConsumeEnrollment call when consumeEnrollmentErr
	// is nil; consumedTokens records the tokens actually consumed so
	// happy-path tests can assert the right one was hit.
	consumeEnrollmentResult db.Enrollment
	consumeEnrollmentErr    error
	consumedTokens          []string
	applyGroupCalls         []db.ApplyInvitationGroupsParams
	applyGroupResult        []int32
	applyGroupErr           error

	// Verify-then-create invite path (attachInviteIdentity) fakes.
	enrollmentByToken    db.Enrollment
	enrollmentByTokenErr error
	lockInviteErr        error
	lockedTokens         []string
	attachCalls          []db.AttachInviteIdentityParams
	attachErr            error
}

func newFakeModesQueries() *fakeModesQueries {
	return &fakeModesQueries{
		accountByIDResults: map[int32]db.Account{},
		accountByUsername:  map[string]db.Account{},
		emailRows:          map[int64]db.AccountEmail{},
		emailPrimary:       map[int32]int64{},
		nextAccountID:      100,
		nextIdentityID:     200,
		// default: identity lookup returns ErrNoRows (first-sight path)
		identityErr: pgx.ErrNoRows,
		// default: username lookup returns ErrNoRows (no collision)
		accountByUsernameErr: pgx.ErrNoRows,
	}
}

func (f *fakeModesQueries) GetAccountIdentityByIssuerSub(_ context.Context, _ db.GetAccountIdentityByIssuerSubParams) (db.AccountIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.identityCalls++
	if len(f.identitySequence) > 0 {
		result := f.identitySequence[0]
		f.identitySequence = f.identitySequence[1:]
		return result.identity, result.err
	}
	return f.identityResult, f.identityErr
}

func (f *fakeModesQueries) GetAccountByID(_ context.Context, id int32) (db.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.accountByIDErr != nil {
		return db.Account{}, f.accountByIDErr
	}
	if a, ok := f.accountByIDResults[id]; ok {
		return a, nil
	}
	return db.Account{}, pgx.ErrNoRows
}

func (f *fakeModesQueries) GetAccountByUsername(_ context.Context, u string) (db.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.accountByUsername[u]; ok {
		return a, nil
	}
	return db.Account{}, f.accountByUsernameErr
}

func (f *fakeModesQueries) InsertAccount(_ context.Context, arg db.InsertAccountParams) (db.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.insertAccountErr != nil {
		return db.Account{}, f.insertAccountErr
	}
	f.insertedAccount = arg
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
	// Index by ID so post-insert GetAccountByID (e.g. federation's
	// post-resolve disabled-account check) finds the row.
	f.accountByIDResults[id] = acct
	return acct, nil
}

func (f *fakeModesQueries) InsertAccountIdentity(_ context.Context, arg db.InsertAccountIdentityParams) (db.AccountIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.insertIdentityErr != nil {
		return db.AccountIdentity{}, f.insertIdentityErr
	}
	f.insertedIdentity = arg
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

func (f *fakeModesQueries) ConfirmAccountIdentity(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.confirmedIdentityID = id
	if f.confirmIdentityErr != nil {
		return f.confirmIdentityErr
	}
	return nil
}

func (f *fakeModesQueries) UpdateAccountDisplayName(_ context.Context, arg db.UpdateAccountDisplayNameParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.displayNameCalls = append(f.displayNameCalls, arg)
	return nil
}

func (f *fakeModesQueries) UpdateAccountIdentityVerifiedData(_ context.Context, arg db.UpdateAccountIdentityVerifiedDataParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.identityDataCalls = append(f.identityDataCalls, arg)
	return f.identityUpdateErr
}

func (f *fakeModesQueries) ConsumeEnrollment(_ context.Context, token string) (db.Enrollment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.consumedTokens = append(f.consumedTokens, token)
	if f.consumeEnrollmentErr != nil {
		return db.Enrollment{}, f.consumeEnrollmentErr
	}
	return f.consumeEnrollmentResult, nil
}

// ConsumeInviteEnrollment delegates to ConsumeEnrollment here — the SQL intent
// restriction (intent='invite') is exercised against real PG by the smoke's
// invite_only federation arc, not by this canned fake (audit OIDCFED-2).
func (f *fakeModesQueries) ConsumeInviteEnrollment(ctx context.Context, token string) (db.Enrollment, error) {
	return f.ConsumeEnrollment(ctx, token)
}

func (f *fakeModesQueries) GetEnrollmentByToken(_ context.Context, token string) (db.Enrollment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.enrollmentByTokenErr != nil {
		return db.Enrollment{}, f.enrollmentByTokenErr
	}
	if f.enrollmentByToken.Token != "" {
		return f.enrollmentByToken, nil
	}
	// No stored row: answer a plain invite so the requirement pre-read
	// succeeds with "not required" — the consume path fakes the rest.
	return db.Enrollment{Token: token, Intent: "invite"}, nil
}

func (f *fakeModesQueries) LockInviteEnrollmentForUpdate(_ context.Context, token string) (db.Enrollment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lockedTokens = append(f.lockedTokens, token)
	if f.lockInviteErr != nil {
		return db.Enrollment{}, f.lockInviteErr
	}
	return f.enrollmentByToken, nil
}

func (f *fakeModesQueries) AttachInviteIdentity(_ context.Context, arg db.AttachInviteIdentityParams) (db.Enrollment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attachCalls = append(f.attachCalls, arg)
	if f.attachErr != nil {
		return db.Enrollment{}, f.attachErr
	}
	return f.enrollmentByToken, nil
}

func (f *fakeModesQueries) getAccountEmailLocked(id int64, accountID int32) (db.GetAccountEmailRow, error) {
	row, ok := f.emailRows[id]
	if !ok || row.AccountID != accountID {
		return db.GetAccountEmailRow{}, pgx.ErrNoRows
	}
	return db.GetAccountEmailRow{
		ID: row.ID, AccountID: row.AccountID, Address: row.Address,
		VerifiedAt: row.VerifiedAt, VerifiedVia: row.VerifiedVia,
		VerifiedByIdpID: row.VerifiedByIdpID, VerifiedByAdminID: row.VerifiedByAdminID,
		CreatedAt: row.CreatedAt, IsPrimary: f.emailPrimary[accountID] == id,
	}, nil
}

func (f *fakeModesQueries) GetAccountByIDForUpdate(ctx context.Context, id int32) (db.Account, error) {
	return f.GetAccountByID(ctx, id)
}

func (f *fakeModesQueries) CountAccountEmails(_ context.Context, accountID int32) (int64, error) {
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

func (f *fakeModesQueries) GetAccountEmailByAddress(_ context.Context, arg db.GetAccountEmailByAddressParams) (db.GetAccountEmailByAddressRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, row := range f.emailRows {
		if row.AccountID == arg.AccountID && strings.EqualFold(row.Address, arg.Lower) {
			return db.GetAccountEmailByAddressRow{
				ID: row.ID, AccountID: row.AccountID, Address: row.Address,
				VerifiedAt: row.VerifiedAt, VerifiedVia: row.VerifiedVia,
				VerifiedByIdpID: row.VerifiedByIdpID, VerifiedByAdminID: row.VerifiedByAdminID,
				CreatedAt: row.CreatedAt, IsPrimary: f.emailPrimary[arg.AccountID] == row.ID,
			}, nil
		}
	}
	return db.GetAccountEmailByAddressRow{}, pgx.ErrNoRows
}

func (f *fakeModesQueries) InsertAccountEmail(_ context.Context, arg db.InsertAccountEmailParams) (db.AccountEmail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextEmailID++
	row := db.AccountEmail{ID: f.nextEmailID, AccountID: arg.AccountID, Address: arg.Address, CreatedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}}
	f.emailRows[row.ID] = row
	return row, nil
}

func (f *fakeModesQueries) InsertAccountEmailVerified(_ context.Context, arg db.InsertAccountEmailVerifiedParams) (db.AccountEmail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextEmailID++
	now := pgtype.Timestamptz{Time: time.Now(), Valid: true}
	row := db.AccountEmail{ID: f.nextEmailID, AccountID: arg.AccountID, Address: arg.Address, VerifiedAt: now, VerifiedVia: arg.VerifiedVia, VerifiedByIdpID: arg.VerifiedByIdpID, VerifiedByAdminID: arg.VerifiedByAdminID, CreatedAt: now}
	f.emailRows[row.ID] = row
	f.absorbedAddresses = append(f.absorbedAddresses, row.Address)
	return row, nil
}

func (f *fakeModesQueries) MarkAccountEmailVerified(_ context.Context, arg db.MarkAccountEmailVerifiedParams) (int64, error) {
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

func (f *fakeModesQueries) DeleteAccountEmail(_ context.Context, arg db.DeleteAccountEmailParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.emailRows[arg.ID]
	if !ok || row.AccountID != arg.AccountID {
		return 0, nil
	}
	delete(f.emailRows, arg.ID)
	return 1, nil
}

func (f *fakeModesQueries) GetAccountEmail(_ context.Context, arg db.GetAccountEmailParams) (db.GetAccountEmailRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getAccountEmailLocked(arg.ID, arg.AccountID)
}

func (f *fakeModesQueries) SetAccountPrimaryEmail(_ context.Context, arg db.SetAccountPrimaryEmailParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.emailPrimary[arg.ID] = arg.PrimaryEmailID.Int64
	return nil
}

func (f *fakeModesQueries) ClearAccountPrimaryEmail(_ context.Context, id int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.emailPrimary, id)
	return nil
}

func (f *fakeModesQueries) PickFallbackPrimary(_ context.Context, arg db.PickFallbackPrimaryParams) (db.PickFallbackPrimaryRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, row := range f.emailRows {
		if row.AccountID == arg.AccountID && row.ID != arg.ID && row.VerifiedAt.Valid {
			return db.PickFallbackPrimaryRow{ID: row.ID, Address: row.Address}, nil
		}
	}
	return db.PickFallbackPrimaryRow{}, pgx.ErrNoRows
}

func (f *fakeModesQueries) CountVerifiedAccountEmailsByAddress(_ context.Context, arg db.CountVerifiedAccountEmailsByAddressParams) (int64, error) {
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

func (f *fakeModesQueries) GetAccountPrimaryEmail(_ context.Context, id int32) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	primaryID, ok := f.emailPrimary[id]
	if !ok {
		return "", pgx.ErrNoRows
	}
	row, ok := f.emailRows[primaryID]
	if !ok {
		return "", pgx.ErrNoRows
	}
	return row.Address, nil
}

// seedVerifiedPrimary installs one verified address as the account's
// primary, for tests that need a pre-existing email state.
func (f *fakeModesQueries) seedVerifiedPrimary(accountID int32, address string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextEmailID++
	now := pgtype.Timestamptz{Time: time.Now(), Valid: true}
	row := db.AccountEmail{
		ID: f.nextEmailID, AccountID: accountID, Address: address,
		VerifiedAt: now, VerifiedVia: pgtype.Text{String: "upstream", Valid: true}, CreatedAt: now,
	}
	f.emailRows[row.ID] = row
	f.emailPrimary[accountID] = row.ID
}

func (f *fakeModesQueries) ApplyInvitationGroups(_ context.Context, arg db.ApplyInvitationGroupsParams) ([]int32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	arg.GroupIds = append([]int32(nil), arg.GroupIds...)
	f.applyGroupCalls = append(f.applyGroupCalls, arg)
	if f.applyGroupErr != nil {
		return nil, f.applyGroupErr
	}
	if f.applyGroupResult != nil {
		return append([]int32(nil), f.applyGroupResult...), nil
	}
	return append([]int32(nil), arg.GroupIds...), nil
}

// recordingAudit captures every audit.Record so tests can assert on
// counts, events, and detail contents.
type recordingAudit struct {
	mu      sync.Mutex
	records []audit.Record
}

func (r *recordingAudit) Record(_ context.Context, rec audit.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, rec)
	return nil
}

func (r *recordingAudit) snapshot() []audit.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]audit.Record, len(r.records))
	copy(out, r.records)
	return out
}

// hasFail reports whether the recording contains an EventFail row whose
// Detail["reason"] equals reason. Used by the 23505-race-mapping tests
// to assert structured audit emission.
func (r *recordingAudit) hasFail(reason string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rec := range r.records {
		if rec.Event != audit.EventFail {
			continue
		}
		if s, ok := rec.Detail["reason"].(string); ok && s == reason {
			return true
		}
	}
	return false
}

// hasEvent reports whether the recording contains a row with that event.
func (r *recordingAudit) hasEvent(event string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rec := range r.records {
		if rec.Event == event {
			return true
		}
	}
	return false
}

// helpers --------------------------------------------------------------

func newIDP(mode string) *federationoidc.Provider {
	return &federationoidc.Provider{
		ID:          42,
		Slug:        "test-idp",
		DisplayName: "Test Identity",
		Protocol:    "oidc",
		Mode:        mode,
		Config:      idpConfig(nil, "", "", ""),
	}
}

func idpConfig(allowedDomains []string, usernameClaim, displayNameClaim, emailClaim string) []byte {
	if allowedDomains == nil {
		allowedDomains = []string{}
	}
	if usernameClaim == "" {
		usernameClaim = "preferred_username"
	}
	if displayNameClaim == "" {
		displayNameClaim = "name"
	}
	if emailClaim == "" {
		emailClaim = "email"
	}
	raw, _ := json.Marshal(struct {
		ConfigurationMode    string         `json:"configurationMode"`
		TokenAuthMethod      string         `json:"tokenAuthMethod"`
		PKCEMethod           string         `json:"pkceMethod"`
		Endpoints            map[string]any `json:"endpoints"`
		IssuerURL            string         `json:"issuerUrl"`
		ClientID             string         `json:"clientId"`
		Scopes               []string       `json:"scopes"`
		AllowedDomains       []string       `json:"allowedDomains"`
		UsernameClaim        string         `json:"usernameClaim"`
		DisplayNameClaim     string         `json:"displayNameClaim"`
		EmailClaim           string         `json:"emailClaim"`
		PictureClaim         string         `json:"pictureClaim"`
		RequireVerifiedEmail bool           `json:"requireVerifiedEmail"`
		AllowPrivateNetwork  bool           `json:"allowPrivateNetwork"`
	}{
		ConfigurationMode: "discovery", TokenAuthMethod: "discovery", PKCEMethod: "S256", Endpoints: map[string]any{"authorization": nil, "token": nil, "userinfo": nil, "jwks": nil},
		IssuerURL: "https://issuer.example/", ClientID: "client", Scopes: []string{"openid"},
		AllowedDomains: allowedDomains, UsernameClaim: usernameClaim, DisplayNameClaim: displayNameClaim,
		EmailClaim: emailClaim, PictureClaim: "picture", RequireVerifiedEmail: true,
	})
	return raw
}

func goodTokens() *federationoidc.VerifiedIdentity {
	return &federationoidc.VerifiedIdentity{
		Issuer:        "https://issuer.example/",
		Subject:       "sub-1",
		Email:         new("alice@example.com"),
		EmailVerified: true,
		Username:      "alice",
		DisplayName:   "Alice Example",
		AMR:           []string{"pwd", "mfa"},
		UpstreamData:  map[string]string{"providerUserId": "usr_123"},
	}
}

func findEvent(records []audit.Record, event string) *audit.Record {
	for i := range records {
		if records[i].Event == event {
			return &records[i]
		}
	}
	return nil
}

// tests ----------------------------------------------------------------

func TestApplyAutoProvision_HappyPath(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	tok := goodTokens()

	out, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !out.IsNew {
		t.Fatalf("want isNew=true, got false")
	}
	if out.AccountID != 100 {
		t.Fatalf("want accountID=100, got %d", out.AccountID)
	}
	if out.Confirmed {
		t.Fatalf("auto-provision must yield Confirmed=false (routes to /welcome gate)")
	}
	if out.IdentityID == 0 {
		t.Fatalf("auto-provision must capture the inserted IdentityID, got 0")
	}

	if q.insertedAccount.Username != "alice" ||
		q.insertedAccount.DisplayName != "Alice Example" ||
		q.insertedAccount.Role != "user" ||
		q.insertedAccount.Disabled {
		t.Fatalf("InsertAccount args wrong: %+v", q.insertedAccount)
	}
	if string(q.insertedAccount.Attributes) != "{}" {
		t.Fatalf("Attributes want '{}', got %q", string(q.insertedAccount.Attributes))
	}
	// webauthn_user_handle is NOT NULL UNIQUE in the schema; auto-provision
	// MUST mint a handle (via acctpkg.GenerateUserHandle) before insert.
	if len(q.insertedAccount.WebauthnUserHandle) == 0 {
		t.Fatalf("WebauthnUserHandle must be non-empty (NOT NULL in schema); got %v", q.insertedAccount.WebauthnUserHandle)
	}

	if q.insertedIdentity.AccountID != 100 ||
		q.insertedIdentity.UpstreamIdpID != idp.ID ||
		q.insertedIdentity.UpstreamIss != tok.Issuer ||
		q.insertedIdentity.UpstreamSub != tok.Subject ||
		!q.insertedIdentity.UpstreamEmail.Valid ||
		q.insertedIdentity.UpstreamEmail.String != *tok.Email ||
		string(q.insertedIdentity.UpstreamData) != `{"providerUserId":"usr_123"}` {
		t.Fatalf("InsertAccountIdentity args wrong: %+v", q.insertedIdentity)
	}

	recs := a.snapshot()
	// The verified upstream address adds an email/verified row before the
	// federation pair (PHB-148 absorption).
	if len(recs) != 3 {
		t.Fatalf("want 3 audit records, got %d (%+v)", len(recs), recs)
	}
	if recs[0].Factor != audit.FactorEmail || recs[0].Event != audit.EventVerified {
		t.Fatalf("want email/verified first, got %+v", recs[0])
	}
	if recs[1].Event != audit.EventRegister || recs[2].Event != audit.EventUse {
		t.Fatalf("want register+use, got %s+%s", recs[1].Event, recs[2].Event)
	}
	for _, r := range recs[1:] {
		if r.Factor != audit.FactorFederationOIDC {
			t.Fatalf("factor: want federation_oidc, got %q", r.Factor)
		}
		if r.AccountID == nil || *r.AccountID != 100 {
			t.Fatalf("account_id: want 100, got %v", r.AccountID)
		}
		if d := r.Detail; d["idp_slug"] != "test-idp" || d["iss"] != tok.Issuer || d["sub"] != tok.Subject {
			t.Fatalf("detail missing iss/sub/slug: %+v", d)
		}
	}
}

func TestApplyAutoProvision_EmptyMetadataPersistsJSONObject(t *testing.T) {
	q := newFakeModesQueries()
	identity := goodTokens()
	identity.UpstreamData = nil

	if _, err := federationoidc.Resolve(context.Background(), q, &recordingAudit{}, newIDP(federationoidc.ModeAutoProvision), identity, nil); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if string(q.insertedIdentity.UpstreamData) != `{}` {
		t.Fatalf("upstream data = %s, want {}", q.insertedIdentity.UpstreamData)
	}
}

func TestApplyAutoProvision_EmailNotVerifiedRejected(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	tok := goodTokens()
	tok.EmailVerified = false

	_, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "email_not_verified" {
		t.Fatalf("want email_not_verified, got %v", err)
	}

	recs := a.snapshot()
	if len(recs) != 1 || recs[0].Event != audit.EventFail {
		t.Fatalf("want 1 fail row, got %+v", recs)
	}
	if recs[0].Detail["reason"] != "email_not_verified" {
		t.Fatalf("reason: want email_not_verified, got %v", recs[0].Detail["reason"])
	}
	if len(q.insertedAccounts) != 0 {
		t.Fatalf("no account should have been inserted")
	}
}

// TestResolverLink_UserinfoFallbackEmailGate pins the gate behind the
// userinfo fallback on the link path, where EmailVerificationSupported
// actually gates (resolveLink): the adapter reports supported=true with
// verified=false when the upstream claims no email_verified, so requireVerifiedEmail
// refuses the link; flipping supported to false must let it through, which is
// the behavior this test protects.
func TestResolverLink_UserinfoFallbackEmailGate(t *testing.T) {
	for name, supported := range map[string]bool{"supported true": true, "supported false": false} {
		t.Run(name, func(t *testing.T) {
			q := newFakeModesQueries()
			q.accountByIDResults[9] = db.Account{ID: 9, Username: "alice"}
			resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)
			provider := genericProvider(federationoidc.ModeAutoProvision)
			identity := *goodTokens()
			identity.EmailVerified = false
			identity.EmailVerificationSupported = supported
			accountID := int32(9)

			_, err := resolver.ResolveIdentity(context.Background(), provider, identity, federationoidc.ResolveContext{
				Intent: federationoidc.IntentLink, LinkAccountID: &accountID,
			})
			if supported {
				if ae := authn.AsAuthError(err); ae == nil || ae.Code != "email_not_verified" {
					t.Fatalf("want email_not_verified, got %v", err)
				}
				if len(q.insertedAccounts) != 0 {
					t.Fatalf("no account should have been inserted")
				}
			} else if err != nil {
				t.Fatalf("unsupported verification must skip the gate, got %v", err)
			}
		})
	}
}

func TestApplyAutoProvision_DomainNotAllowedRejected(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	idp.Config = idpConfig([]string{"corp.example", "other.example"}, "", "", "")
	tok := goodTokens() // alice@example.com

	_, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "invite_required" {
		t.Fatalf("want invite_required, got %v", err)
	}

	recs := a.snapshot()
	if len(recs) != 1 || recs[0].Event != audit.EventFail {
		t.Fatalf("want 1 fail row, got %+v", recs)
	}
	if recs[0].Detail["reason"] != "domain_not_allowed" {
		t.Fatalf("reason: want domain_not_allowed, got %v", recs[0].Detail["reason"])
	}
}

func TestApplyAutoProvision_DomainAllowedCaseInsensitive(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	idp.Config = idpConfig([]string{"EXAMPLE.com"}, "", "", "")
	tok := goodTokens() // alice@example.com

	if _, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil); err != nil {
		t.Fatalf("expected provision to succeed (case-insensitive domain match), got %v", err)
	}
}

func TestApplyAutoProvision_UsernameCollisionRejected(t *testing.T) {
	q := newFakeModesQueries()
	q.accountByUsername["alice"] = db.Account{ID: 7, Username: "alice"}
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	tok := goodTokens()

	_, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "username_collision" {
		t.Fatalf("want username_collision, got %v", err)
	}

	recs := a.snapshot()
	if len(recs) != 1 || recs[0].Event != audit.EventFail {
		t.Fatalf("want 1 fail row, got %+v", recs)
	}
	if recs[0].Detail["reason"] != "username_collision" {
		t.Fatalf("reason: want username_collision, got %v", recs[0].Detail["reason"])
	}
	if recs[0].Detail["username"] != "alice" {
		t.Fatalf("username in detail: want alice, got %v", recs[0].Detail["username"])
	}
}

func TestApplyAutoProvision_MissingPreferredUsername(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	tok := goodTokens()
	tok.Username = ""

	_, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if err == nil {
		t.Fatal("want error for missing preferred_username")
	}
	if ae := authn.AsAuthError(err); ae != nil {
		t.Fatalf("missing preferred_username should not be an AuthError (it's a config bug -> 500), got %v", ae)
	}
}

// pgUniqueViolation returns a *pgconn.PgError carrying SQLSTATE 23505 so
// tests can simulate a lost race against a concurrent insert. Used by the
// race-mapping tests below — exercises the isUniqueViolation branches in
// applyAutoProvision / applyInviteProvision.
func pgUniqueViolation(constraint string) error {
	return &pgconn.PgError{Code: "23505", ConstraintName: constraint}
}

// TestApplyAutoProvision_UsernameRaceMapsToCollisionError covers the
// READ COMMITTED race window: the collision check passes (no row with
// this username yet), but InsertAccount returns 23505 because another
// concurrent tx claimed the username between our check and our insert.
// Must surface as ErrUsernameCollision (clean 4xx + audit) instead of a
// wrapped 500.
func TestApplyAutoProvision_UsernameRaceMapsToCollisionError(t *testing.T) {
	q := newFakeModesQueries()
	q.insertAccountErr = pgUniqueViolation("account_username_key")
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)

	_, err := federationoidc.Resolve(context.Background(), q, a, idp, goodTokens(), nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "username_collision" {
		t.Fatalf("want username_collision AuthError, got %v", err)
	}
	if !a.hasFail("username_collision") {
		t.Errorf("want audit fail reason=username_collision; got %+v", a.records)
	}
}

// TestApplyAutoProvision_IdentityConflictRaceMapsToInviteRequired covers
// the (upstream_iss, upstream_sub) UNIQUE race: InsertAccount succeeds,
// but InsertAccountIdentity loses to a concurrent callback that already
// bound the same upstream sub to a different account. Collapse onto
// ErrInviteRequired (matches LinkCallback link_conflict pattern) so we
// don't enumerate "which other account owns this identity".
func TestApplyAutoProvision_IdentityConflictRaceMapsToInviteRequired(t *testing.T) {
	q := newFakeModesQueries()
	q.insertIdentityErr = pgUniqueViolation("account_identity_upstream_iss_sub_key")
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)

	_, err := federationoidc.Resolve(context.Background(), q, a, idp, goodTokens(), nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "invite_required" {
		t.Fatalf("want invite_required AuthError, got %v", err)
	}
	if !a.hasFail("identity_conflict") {
		t.Errorf("want audit fail reason=identity_conflict; got %+v", a.records)
	}
}

// TestApplyInviteOnly_UsernameRaceMapsToCollisionError mirrors the
// auto_provision race test but for the invite path. Same READ COMMITTED
// window; same expected mapping.
func TestApplyInviteOnly_UsernameRaceMapsToCollisionError(t *testing.T) {
	q := newFakeModesQueries()
	q.consumeEnrollmentResult = makeInviteEnrollment("test-idp", "user", nil)
	q.insertAccountErr = pgUniqueViolation("account_username_key")
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)

	_, err := federationoidc.ApplyInviteProvisionForTest(context.Background(), q, a, idp, goodTokens(), "invite-token-xyz", nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "username_collision" {
		t.Fatalf("want username_collision AuthError, got %v", err)
	}
	if !a.hasFail("username_collision") {
		t.Errorf("want audit fail reason=username_collision; got %+v", a.records)
	}
}

// TestApplyInviteOnly_IdentityConflictRaceMapsToDedicatedError mirrors
// the auto_provision identity-conflict race for the invite path.
func TestApplyInviteOnly_IdentityConflictRaceMapsToDedicatedError(t *testing.T) {
	q := newFakeModesQueries()
	q.consumeEnrollmentResult = makeInviteEnrollment("test-idp", "user", nil)
	q.insertIdentityErr = pgUniqueViolation("account_identity_upstream_iss_sub_key")
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)

	_, err := federationoidc.ApplyInviteProvisionForTest(context.Background(), q, a, idp, goodTokens(), "invite-token-xyz", nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "federation_identity_conflict" || ae.Details["federationName"] != "Test Identity" {
		t.Fatalf("want named federation_identity_conflict AuthError, got %v", err)
	}
	if !a.hasFail("identity_conflict") {
		t.Errorf("want audit fail reason=identity_conflict; got %+v", a.records)
	}
}

func makeInviteEnrollment(slug, role string, attrs []byte) db.Enrollment {
	return db.Enrollment{
		Token:                   "invite-token-xyz",
		Intent:                  "invite",
		ExpectedUpstreamIdpSlug: pgtype.Text{String: slug, Valid: true},
		TemplateRole:            pgtype.Text{String: role, Valid: true},
		TemplateAttributes:      attrs,
	}
}

func TestApplyInviteOnly_NoTokenRejects(t *testing.T) {
	// Driving via Resolve with mode=invite_only and no FedState invite token:
	// this is what happens when someone hits /federation/{slug}/login directly
	// on an invite_only IdP. The login rejection path emits
	// no_account_invite_only and rejects with invite_required.
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)
	tok := goodTokens()

	_, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "invite_required" {
		t.Fatalf("want invite_required, got %v", err)
	}
	recs := a.snapshot()
	if len(recs) != 1 || recs[0].Event != audit.EventFail {
		t.Fatalf("want 1 fail row, got %+v", recs)
	}
	if recs[0].Detail["reason"] != "no_account_invite_only" {
		t.Fatalf("reason: want no_account_invite_only, got %v", recs[0].Detail["reason"])
	}
	if len(q.consumedTokens) != 0 {
		t.Fatalf("ConsumeInviteEnrollment must not be called on the login path; got %v", q.consumedTokens)
	}
}

func TestApplyInviteOnly_TemplateRoleAndAttributesApplied(t *testing.T) {
	// The one extra power an invite has over free auto-provisioning: the
	// template carries the account's role and initial attributes.
	q := newFakeModesQueries()
	q.consumeEnrollmentResult = makeInviteEnrollment(
		"test-idp", "admin", []byte(`{"team":"ops"}`),
	)
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)

	if _, err := federationoidc.ApplyInviteProvisionForTest(
		context.Background(), q, a, idp, goodTokens(), "invite-token-xyz", nil,
	); err != nil {
		t.Fatalf("applyInviteProvision: %v", err)
	}
	if q.insertedAccount.Role != "admin" {
		t.Errorf("Role = %q, want admin (from template)", q.insertedAccount.Role)
	}
	if string(q.insertedAccount.Attributes) != `{"team":"ops"}` {
		t.Errorf("Attributes = %q, want template JSON", string(q.insertedAccount.Attributes))
	}
}

func TestApplyInviteOnly_FixedUsernameAndGroupsApplied(t *testing.T) {
	q := newFakeModesQueries()
	enrollmentRow := makeInviteEnrollment("test-idp", "user", nil)
	enrollmentRow.TemplateUsername = pgtype.Text{String: "fixed-user", Valid: true}
	enrollmentRow.GroupIds = []int32{12, 7}
	enrollmentRow.CreatedByAccountID = pgtype.Int4{Int32: 42, Valid: true}
	q.consumeEnrollmentResult = enrollmentRow
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)
	tokens := goodTokens()
	tokens.Username = "upstream-user"

	if _, err := federationoidc.ApplyInviteProvisionForTest(
		context.Background(), q, a, idp, tokens, "invite-token-xyz", nil,
	); err != nil {
		t.Fatalf("applyInviteProvision: %v", err)
	}
	if q.insertedAccount.Username != "fixed-user" {
		t.Fatalf("username = %q, want fixed-user", q.insertedAccount.Username)
	}
	if q.insertedAccount.DisplayName != tokens.DisplayName {
		t.Fatalf("display name = %q, want upstream display name %q", q.insertedAccount.DisplayName, tokens.DisplayName)
	}
	if len(q.applyGroupCalls) != 1 {
		t.Fatalf("group calls = %d, want 1", len(q.applyGroupCalls))
	}
	call := q.applyGroupCalls[0]
	if call.AccountID != 100 || !call.CreatedBy.Valid || call.CreatedBy.Int32 != 42 ||
		len(call.GroupIds) != 2 || call.GroupIds[0] != 12 || call.GroupIds[1] != 7 {
		t.Fatalf("group call = %+v", call)
	}
}

func TestApplyInviteOnly_FixedUsernameCollisionUsesEnrollmentError(t *testing.T) {
	q := newFakeModesQueries()
	enrollmentRow := makeInviteEnrollment("test-idp", "user", nil)
	enrollmentRow.TemplateUsername = pgtype.Text{String: "fixed-user", Valid: true}
	q.consumeEnrollmentResult = enrollmentRow
	q.accountByUsername["fixed-user"] = db.Account{ID: 7, Username: "fixed-user"}

	_, err := federationoidc.ApplyInviteProvisionForTest(
		context.Background(), q, &recordingAudit{}, newIDP(federationoidc.ModeInviteOnly), goodTokens(), "invite-token-xyz", nil,
	)
	if authErr := authn.AsAuthError(err); authErr == nil || authErr.Code != "username_taken" {
		t.Fatalf("error = %v, want username_taken", err)
	}
}

func TestApplyInviteOnly_UnavailableGroupsRejected(t *testing.T) {
	q := newFakeModesQueries()
	enrollmentRow := makeInviteEnrollment("test-idp", "user", nil)
	enrollmentRow.GroupIds = []int32{12, 404}
	q.consumeEnrollmentResult = enrollmentRow
	q.applyGroupResult = []int32{12}

	_, err := federationoidc.ApplyInviteProvisionForTest(
		context.Background(), q, &recordingAudit{}, newIDP(federationoidc.ModeInviteOnly), goodTokens(), "invite-token-xyz", nil,
	)
	if authErr := authn.AsAuthError(err); authErr == nil || authErr.Code != "invitation_groups_unavailable" {
		t.Fatalf("error = %v, want invitation_groups_unavailable", err)
	}
}

func TestApplyInviteOnly_MissingUsernameClaimFailsWithoutConsuming(t *testing.T) {
	// A missing username claim is a provider misconfiguration: the tx fails,
	// the invite stays redeemable, no account appears. The error must be the
	// plain server error (same wording as applyAutoProvision), NOT the
	// user-facing invalid_username AuthError page.
	q := newFakeModesQueries()
	q.consumeEnrollmentResult = makeInviteEnrollment("test-idp", "user", nil)
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)
	tok := goodTokens()
	tok.Username = ""

	_, err := federationoidc.ApplyInviteProvisionForTest(
		context.Background(), q, a, idp, tok, "invite-token-xyz", nil,
	)
	wantErr := `federation/oidc: upstream provided no "preferred_username" claim (idp="test-idp", sub="sub-1")`
	if err == nil || err.Error() != wantErr {
		t.Fatalf("missing claim error = %v, want %q", err, wantErr)
	}
	if authErr := authn.AsAuthError(err); authErr != nil {
		t.Fatalf("missing claim must not surface as a user-facing AuthError page; got %v", authErr)
	}
	if len(q.insertedAccounts) != 0 {
		t.Fatalf("no account should be inserted; got %+v", q.insertedAccounts)
	}
	if len(q.consumedTokens) != 1 {
		t.Fatalf("consume must have been attempted inside the tx; got %v", q.consumedTokens)
	}
}

func TestApplyInviteOnly_IdentityAlreadyBoundRejects(t *testing.T) {
	// The authoritative in-tx lookup hits: this upstream identity is already
	// bound, so provisioning is refused (identity_conflict). Critically NOT
	// applyAutoProvision's sign-in branch — the template role/attributes
	// would be dropped. The tx rolls back, so the invite is NOT consumed.
	q := newFakeModesQueries()
	q.identitySequence = []identityLookup{
		{identity: db.AccountIdentity{ID: 300, AccountID: 77, UpstreamIdpID: 42}, err: nil},
	}
	q.consumeEnrollmentResult = makeInviteEnrollment("test-idp", "user", nil)
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)

	_, err := federationoidc.ApplyInviteProvisionForTest(
		context.Background(), q, a, idp, goodTokens(), "invite-token-xyz", nil,
	)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "federation_identity_conflict" || ae.Details["federationName"] != "Test Identity" {
		t.Fatalf("want named federation_identity_conflict, got %v", err)
	}
	if !a.hasFail("identity_conflict") {
		t.Errorf("want audit fail reason=identity_conflict; got %+v", a.snapshot())
	}
	if len(q.consumedTokens) != 0 {
		t.Errorf("invite must not be consumed on identity conflict; got %v", q.consumedTokens)
	}
}

func TestApplyInviteOnly_HappyPath(t *testing.T) {
	q := newFakeModesQueries()
	q.consumeEnrollmentResult = makeInviteEnrollment(
		"test-idp", "user", []byte(`{"key":"val"}`),
	)
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)
	tok := goodTokens()

	out, err := federationoidc.ApplyInviteProvisionForTest(
		context.Background(), q, a, idp, tok, "invite-token-xyz", nil,
	)
	if err != nil {
		t.Fatalf("applyInviteOnly: %v", err)
	}
	if !out.IsNew {
		t.Fatalf("want isNew=true, got false")
	}
	if out.AccountID != 100 {
		t.Fatalf("want accountID=100, got %d", out.AccountID)
	}
	// The invite IS the authorization, but the identity stays unconfirmed:
	// the /welcome confirmation is the invitee's "this is me" step, so the
	// HTTP layer signs a confirmation grant instead of a session.
	if out.Confirmed {
		t.Fatalf("invite provisioning must leave the identity unconfirmed")
	}
	if !out.OfferLocalSignin {
		t.Fatalf("invite provisioning must offer the local sign-in step after /welcome")
	}

	if len(q.consumedTokens) != 1 || q.consumedTokens[0] != "invite-token-xyz" {
		t.Fatalf("ConsumeEnrollment tokens = %v, want [invite-token-xyz]", q.consumedTokens)
	}
	if q.insertedAccount.Username != "alice" ||
		q.insertedAccount.DisplayName != "Alice Example" ||
		q.insertedAccount.Role != "user" {
		t.Fatalf("InsertAccount args wrong: %+v", q.insertedAccount)
	}
	if string(q.insertedAccount.Attributes) != `{"key":"val"}` {
		t.Errorf("Attributes = %q, want template JSON", string(q.insertedAccount.Attributes))
	}
	if len(q.insertedAccount.WebauthnUserHandle) == 0 {
		t.Errorf("WebauthnUserHandle must be non-empty")
	}
	if q.insertedIdentity.AccountID != 100 ||
		q.insertedIdentity.UpstreamIss != tok.Issuer ||
		q.insertedIdentity.UpstreamSub != tok.Subject ||
		string(q.insertedIdentity.UpstreamData) != `{"providerUserId":"usr_123"}` {
		t.Fatalf("InsertAccountIdentity args wrong: %+v", q.insertedIdentity)
	}

	recs := a.snapshot()
	reg := findEvent(recs, audit.EventRegister)
	if reg == nil {
		t.Fatal("missing audit Register")
	}
	if reg.Detail["reason"] != "invite_provisioned" {
		t.Errorf("Register reason = %v, want invite_provisioned", reg.Detail["reason"])
	}
}

func TestApplyInviteOnly_ConsumedOrExpired(t *testing.T) {
	q := newFakeModesQueries()
	q.consumeEnrollmentErr = pgx.ErrNoRows
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)
	tok := goodTokens()

	_, err := federationoidc.ApplyInviteProvisionForTest(
		context.Background(), q, a, idp, tok, "stale-token", nil,
	)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "invite_required" {
		t.Fatalf("want invite_required, got %v", err)
	}
	recs := a.snapshot()
	if r := recs[0].Detail["reason"]; r != "invite_consumed_or_expired" {
		t.Errorf("reason = %v, want invite_consumed_or_expired", r)
	}
	if len(q.insertedAccounts) != 0 {
		t.Errorf("no account should have been inserted, got %d", len(q.insertedAccounts))
	}
}

func TestApplyInviteOnly_EmptySlugBindingIsUnbound(t *testing.T) {
	// An empty expected_upstream_idp_slug names no provider, so it is not a
	// mismatch with the provider the invitee selected: start-federation already
	// let this invite through as unbound, and refusing it here would strand the
	// invitee on invite_required after they had authenticated upstream.
	q := newFakeModesQueries()
	q.consumeEnrollmentResult = makeInviteEnrollment("", "user", nil)
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)

	out, err := federationoidc.ApplyInviteProvisionForTest(
		context.Background(), q, a, idp, goodTokens(), "invite-token-xyz", nil,
	)
	if err != nil {
		t.Fatalf("applyInviteProvision: %v", err)
	}
	if !out.IsNew {
		t.Error("want a freshly provisioned account (isNew=true)")
	}
	if a.hasFail("invite_slug_mismatch") {
		t.Errorf("empty binding must not audit as a slug mismatch; got %+v", a.snapshot())
	}
}

func TestApplyInviteOnly_SlugMismatch(t *testing.T) {
	q := newFakeModesQueries()
	// Enrollment was minted for "other-idp"; we're driving against idp.Slug="test-idp".
	q.consumeEnrollmentResult = makeInviteEnrollment(
		"other-idp", "user", nil,
	)
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)
	tok := goodTokens()

	_, err := federationoidc.ApplyInviteProvisionForTest(
		context.Background(), q, a, idp, tok, "invite-token-xyz", nil,
	)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "federation_invite_provider_mismatch" || ae.Details["federationName"] != "Test Identity" {
		t.Fatalf("want named federation_invite_provider_mismatch, got %v", err)
	}
	recs := a.snapshot()
	if r := recs[0].Detail["reason"]; r != "invite_slug_mismatch" {
		t.Errorf("reason = %v, want invite_slug_mismatch", r)
	}
	if len(q.insertedAccounts) != 0 {
		t.Errorf("no account should have been inserted, got %d", len(q.insertedAccounts))
	}
}

func TestApplyInviteOnly_UsernameCollision(t *testing.T) {
	q := newFakeModesQueries()
	q.consumeEnrollmentResult = makeInviteEnrollment(
		"test-idp", "user", nil,
	)
	// Existing local account already owns "alice".
	q.accountByUsername["alice"] = db.Account{ID: 7, Username: "alice"}
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)
	tok := goodTokens()

	_, err := federationoidc.ApplyInviteProvisionForTest(
		context.Background(), q, a, idp, tok, "invite-token-xyz", nil,
	)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "username_collision" {
		t.Fatalf("want username_collision, got %v", err)
	}
	recs := a.snapshot()
	if r := recs[0].Detail["reason"]; r != "username_collision" {
		t.Errorf("reason = %v, want username_collision", r)
	}
	if len(q.insertedAccounts) != 0 {
		t.Errorf("no account should have been inserted (collision fired first); got %d", len(q.insertedAccounts))
	}
}

func TestApplyLinkOnly_NoExistingIdentity_Rejects(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeLinkOnly)
	tok := goodTokens()

	_, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "link_required" {
		t.Fatalf("want link_required, got %v", err)
	}

	recs := a.snapshot()
	if len(recs) != 1 || recs[0].Event != audit.EventFail {
		t.Fatalf("want 1 fail row, got %+v", recs)
	}
	if recs[0].Detail["reason"] != "link_required" {
		t.Fatalf("reason: want link_required, got %v", recs[0].Detail["reason"])
	}
}

func TestResolve_InviteOnlyUnknownIdentityRejectsWithAudit(t *testing.T) {
	// A login (no invite token in play) on an invite_only IdP with no bound
	// identity must be rejected with invite_required and audited as
	// no_account_invite_only — never provision anything.
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)

	_, err := federationoidc.Resolve(context.Background(), q, a, idp, goodTokens(), nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "invite_required" {
		t.Fatalf("want invite_required, got %v", err)
	}
	recs := a.snapshot()
	if len(recs) != 1 || recs[0].Event != audit.EventFail {
		t.Fatalf("want 1 fail row, got %+v", recs)
	}
	if recs[0].Detail["reason"] != "no_account_invite_only" {
		t.Fatalf("reason: want no_account_invite_only, got %v", recs[0].Detail["reason"])
	}
	if len(q.insertedAccounts) != 0 || q.insertedIdentity.AccountID != 0 {
		t.Fatalf("unknown identity was provisioned: accounts=%+v identity=%+v", q.insertedAccounts, q.insertedIdentity)
	}
}

func TestResolve_InviteOnlyBoundIdentitySignsIn(t *testing.T) {
	// Once the (iss, sub) identity is bound, an invite_only IdP must behave
	// like any other at login: sync claims and sign the user in.
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeInviteOnly)
	tok := goodTokens()
	q.accountByIDResults[55] = db.Account{ID: 55, Username: "alice", DisplayName: "Stale Name"}
	q.identityErr = nil
	q.identityResult = db.AccountIdentity{
		ID:            300,
		AccountID:     55,
		UpstreamIdpID: 42,
		UpstreamIss:   tok.Issuer,
		UpstreamSub:   tok.Subject,
		ConfirmedAt:   pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}

	out, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if out.AccountID != 55 || out.IsNew || !out.Confirmed {
		t.Fatalf("outcome = %+v, want existing confirmed sign-in", out)
	}
	if len(q.insertedAccounts) != 0 {
		t.Fatalf("bound identity was reprovisioned: %+v", q.insertedAccounts)
	}
	if findEvent(a.snapshot(), audit.EventUse) == nil {
		t.Fatal("missing audit Use")
	}
}

func TestResolve_LinkOnlyUnknownIdentityStillRecordsLinkRequired(t *testing.T) {
	// The shared login rejection path must keep the per-mode audit reason:
	// link_only still records link_required (not the new invite reason).
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeLinkOnly)

	_, err := federationoidc.Resolve(context.Background(), q, a, idp, goodTokens(), nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "link_required" {
		t.Fatalf("want link_required, got %v", err)
	}
	recs := a.snapshot()
	if len(recs) != 1 || recs[0].Detail["reason"] != "link_required" {
		t.Fatalf("want single link_required fail row, got %+v", recs)
	}
}

func TestResolve_ExistingIdentitySyncsClaims(t *testing.T) {
	q := newFakeModesQueries()
	// Identity exists, with stale display_name + upstream_email.
	q.identityErr = nil
	q.identityResult = db.AccountIdentity{
		ID:            300,
		AccountID:     50,
		UpstreamIdpID: 42,
		UpstreamIss:   "https://issuer.example/",
		UpstreamSub:   "sub-1",
		UpstreamEmail: pgtype.Text{String: "alice-old@example.com", Valid: true},
		ConfirmedAt:   pgtype.Timestamptz{Time: time.Now(), Valid: true}, // already confirmed
	}
	q.accountByIDResults[50] = db.Account{ID: 50, Username: "alice", DisplayName: "Alice Old"}

	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	tok := goodTokens() // Name: "Alice Example", Email: "alice@example.com"

	out, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if out.IsNew {
		t.Fatalf("want isNew=false, got true")
	}
	if out.AccountID != 50 {
		t.Fatalf("want accountID=50, got %d", out.AccountID)
	}
	if !out.Confirmed {
		t.Fatalf("confirmed re-login must yield Confirmed=true")
	}
	if out.IdentityID != 300 {
		t.Fatalf("want IdentityID=300, got %d", out.IdentityID)
	}

	if len(q.displayNameCalls) != 1 {
		t.Fatalf("want 1 UpdateAccountDisplayName call, got %d", len(q.displayNameCalls))
	}
	if q.displayNameCalls[0].ID != 50 || q.displayNameCalls[0].DisplayName != "Alice Example" {
		t.Fatalf("display-name args wrong: %+v", q.displayNameCalls[0])
	}
	if len(q.identityDataCalls) != 1 {
		t.Fatalf("want 1 UpdateAccountIdentityVerifiedData call, got %d", len(q.identityDataCalls))
	}
	if q.identityDataCalls[0].ID != 300 ||
		!q.identityDataCalls[0].UpstreamEmail.Valid ||
		q.identityDataCalls[0].UpstreamEmail.String != "alice@example.com" ||
		string(q.identityDataCalls[0].UpstreamData) != `{"providerUserId":"usr_123"}` {
		t.Fatalf("identity-data update args wrong: %+v", q.identityDataCalls[0])
	}

	recs := a.snapshot()
	// PHB-148: first login with a verified upstream address absorbs it (an
	// email/verified row) before the federation use row.
	if len(recs) != 2 || recs[1].Event != audit.EventUse {
		t.Fatalf("want email-verified + use rows, got %+v", recs)
	}
	if recs[1].AccountID == nil || *recs[1].AccountID != 50 {
		t.Fatalf("audit account_id: want 50, got %v", recs[1].AccountID)
	}
}

func TestResolve_ExistingIdentityAlwaysRefreshesVerifiedData(t *testing.T) {
	q := newFakeModesQueries()
	q.identityErr = nil
	q.identityResult = db.AccountIdentity{
		ID:            300,
		AccountID:     50,
		UpstreamIdpID: 42,
		UpstreamIss:   "https://issuer.example/",
		UpstreamSub:   "sub-1",
		UpstreamEmail: pgtype.Text{String: "alice@example.com", Valid: true},
		UpstreamData:  []byte(`{"providerUserId":"usr_123"}`),
		// Confirmed so this exercises a successful re-login rather than the
		// unconfirmed welcome-gate branch.
		ConfirmedAt: pgtype.Timestamptz{Time: time.Unix(1, 0), Valid: true},
	}
	q.accountByIDResults[50] = db.Account{ID: 50, Username: "alice", DisplayName: "Alice Example"}

	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	tok := goodTokens()

	if _, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil); err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if len(q.displayNameCalls) != 0 {
		t.Fatalf("want 0 display-name updates (no diff), got %d", len(q.displayNameCalls))
	}
	if len(q.identityDataCalls) != 1 {
		t.Fatalf("want verified identity data refreshed once, got %d", len(q.identityDataCalls))
	}
}

func TestResolverRejectsOversizeUpstreamDataBeforeQueries(t *testing.T) {
	q := newFakeModesQueries()
	identity := *goodTokens()
	identity.UpstreamData = map[string]string{"key": string(make([]byte, 1025))}
	resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)

	if _, err := resolver.ResolveIdentity(context.Background(), genericProvider(federationoidc.ModeAutoProvision), identity, federationoidc.ResolveContext{Intent: federationoidc.IntentLogin}); err == nil {
		t.Fatal("expected oversized upstream data rejection")
	}
	if q.identityCalls != 0 {
		t.Fatalf("identity queries = %d, want 0", q.identityCalls)
	}
}

func TestResolve_IdentityDataUpdateFailureRejectsResolution(t *testing.T) {
	q := newFakeModesQueries()
	q.identityErr = nil
	q.identityResult = db.AccountIdentity{
		ID:            300,
		AccountID:     50,
		UpstreamIdpID: 42,
		UpstreamIss:   "https://issuer.example/",
		UpstreamSub:   "sub-1",
		UpstreamEmail: pgtype.Text{String: "alice@example.com", Valid: true},
		UpstreamData:  []byte(`{"providerUserId":"stale"}`),
		ConfirmedAt:   pgtype.Timestamptz{Time: time.Unix(1, 0), Valid: true},
	}
	q.accountByIDResults[50] = db.Account{
		ID:          50,
		Username:    "alice",
		DisplayName: "Alice Example",
	}
	q.seedVerifiedPrimary(50, "alice@example.com")
	q.identityUpdateErr = errors.New("identity update failed")
	a := &recordingAudit{}

	if _, err := federationoidc.Resolve(context.Background(), q, a, newIDP(federationoidc.ModeAutoProvision), goodTokens(), nil); err == nil {
		t.Fatal("expected identity metadata update failure")
	}
	if len(q.identityDataCalls) != 1 {
		t.Fatalf("identity data calls = %d, want 1", len(q.identityDataCalls))
	}
	if len(a.snapshot()) != 0 {
		t.Fatalf("failed resolution emitted audit success: %+v", a.snapshot())
	}
}

// TestResolve_ExistingUnconfirmed_NotConfirmed covers a re-login against an
// account_identity whose confirmed_at IS NULL (the user abandoned the /welcome
// gate previously, or a federated invite is still pending). Resolve must report
// Confirmed=false with the EXISTING account+identity ids (no re-insert) so the
// HTTP layer routes back to the confirmation gate, and MUST NOT emit a Use
// audit (the Use is recorded on confirm in Task 6).
func TestResolve_ExistingUnconfirmed_NotConfirmed(t *testing.T) {
	q := newFakeModesQueries()
	q.identityErr = nil
	q.identityResult = db.AccountIdentity{
		ID:            5,
		AccountID:     9,
		UpstreamIdpID: 42,
		UpstreamIss:   "https://issuer.example/",
		UpstreamSub:   "sub-1",
		UpstreamEmail: pgtype.Text{String: "alice@example.com", Valid: true},
		ConfirmedAt:   pgtype.Timestamptz{}, // pending — NULL confirmed_at
	}
	q.accountByIDResults[9] = db.Account{ID: 9, Username: "alice", DisplayName: "Alice Example"}

	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	tok := goodTokens()

	out, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if out.Confirmed {
		t.Fatalf("pending identity must yield Confirmed=false")
	}
	if out.AccountID != 9 {
		t.Fatalf("want AccountID=9 (existing), got %d", out.AccountID)
	}
	if out.IdentityID != 5 {
		t.Fatalf("want IdentityID=5 (existing), got %d", out.IdentityID)
	}
	if out.IsNew {
		t.Fatalf("want IsNew=false (no re-insert), got true")
	}
	// No re-insert of either an account or an identity.
	if len(q.insertedAccounts) != 0 {
		t.Fatalf("pending re-login must not insert an account; got %d", len(q.insertedAccounts))
	}
	// MUST NOT audit Use for an unconfirmed identity (recorded on confirm).
	if findEvent(a.snapshot(), audit.EventUse) != nil {
		t.Fatalf("unconfirmed re-login must NOT emit a Use audit (recorded on confirm)")
	}
}

// TestResolve_ExistingConfirmed_Confirmed covers a normal returning user: the
// account_identity has a valid confirmed_at. Resolve issues Confirmed=true and
// emits the Use audit as it always has.
func TestResolve_ExistingConfirmed_Confirmed(t *testing.T) {
	q := newFakeModesQueries()
	q.identityErr = nil
	q.identityResult = db.AccountIdentity{
		ID:            5,
		AccountID:     9,
		UpstreamIdpID: 42,
		UpstreamIss:   "https://issuer.example/",
		UpstreamSub:   "sub-1",
		UpstreamEmail: pgtype.Text{String: "alice@example.com", Valid: true},
		ConfirmedAt:   pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
	q.accountByIDResults[9] = db.Account{ID: 9, Username: "alice", DisplayName: "Alice Example"}

	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	tok := goodTokens()

	out, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !out.Confirmed {
		t.Fatalf("confirmed identity must yield Confirmed=true")
	}
	if out.AccountID != 9 || out.IdentityID != 5 || out.IsNew {
		t.Fatalf("want {AccountID:9 IdentityID:5 IsNew:false}, got %+v", out)
	}
	if findEvent(a.snapshot(), audit.EventUse) == nil {
		t.Fatalf("confirmed re-login must emit a Use audit")
	}
}

// TestApplyAutoProvision_NotConfirmed asserts the first-sight auto_provision
// path yields a PENDING identity: Confirmed=false, IsNew=true, with a captured
// IdentityID. The user must confirm on /welcome before a session is issued.
func TestApplyAutoProvision_NotConfirmed(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	tok := goodTokens()

	out, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if out.Confirmed {
		t.Fatalf("auto-provision must yield Confirmed=false")
	}
	if !out.IsNew {
		t.Fatalf("auto-provision must yield IsNew=true")
	}
	if out.IdentityID == 0 {
		t.Fatalf("auto-provision must capture a non-zero IdentityID")
	}
	// Auto-provision must NOT confirm the identity (no ConfirmAccountIdentity).
	if q.confirmedIdentityID != 0 {
		t.Fatalf("auto-provision must NOT call ConfirmAccountIdentity; got id=%d", q.confirmedIdentityID)
	}
}

func TestResolve_NilArgs(t *testing.T) {
	if _, err := federationoidc.Resolve(context.Background(), newFakeModesQueries(), &recordingAudit{}, nil, goodTokens(), nil); err == nil {
		t.Fatal("want error for nil idp")
	}
	if _, err := federationoidc.Resolve(context.Background(), newFakeModesQueries(), &recordingAudit{}, newIDP(federationoidc.ModeAutoProvision), nil, nil); err == nil {
		t.Fatal("want error for nil tokens")
	}
}

// Compile-time guard: db.Queries (which satisfies db.Querier) must
// satisfy the narrow ModesQueries interface. If sqlc regenerates a
// signature out of sync with the interface, this fails the build.
var _ federationoidc.ModesQueries = (*db.Queries)(nil)

// TestApplyAutoProvision_HonorsUsernameClaimOverride exercises an
// Entra-style upstream: no preferred_username, the admin configured
// username_claim="upn" instead. The new code must read raw["upn"] and
// insert that as the local Username.
func TestApplyAutoProvision_HonorsUsernameClaimOverride(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	idp.Config = idpConfig(nil, "upn", "", "")

	tok := goodTokens()
	tok.Username = "alice-upn"

	out, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !out.IsNew || out.AccountID != 100 {
		t.Fatalf("want new id=100, got id=%d isNew=%v", out.AccountID, out.IsNew)
	}
	if q.insertedAccount.Username != "alice-upn" {
		t.Errorf("InsertAccount.Username = %q, want alice-upn (from raw[upn])", q.insertedAccount.Username)
	}
}

// TestApplyAutoProvision_HonorsEmailClaimOverride exercises an upstream
// that ships "mail" instead of "email" (Entra v1 token shape). The
// allowed_domains check AND the stored UpstreamEmail must both come
// from raw["mail"] — anything else means the gates fall out of sync
// with the persisted value.
func TestApplyAutoProvision_HonorsEmailClaimOverride(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	idp.Config = idpConfig([]string{"corp.example"}, "", "", "mail")

	tok := goodTokens()
	tok.Email = new("alice@corp.example")

	out, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if err != nil {
		t.Fatalf("Resolve: %v (domainAllowed must read raw[mail])", err)
	}
	if !out.IsNew || out.AccountID != 100 {
		t.Fatalf("want new id=100, got id=%d isNew=%v", out.AccountID, out.IsNew)
	}
	if !q.insertedIdentity.UpstreamEmail.Valid ||
		q.insertedIdentity.UpstreamEmail.String != "alice@corp.example" {
		t.Errorf("InsertAccountIdentity.UpstreamEmail = %+v, want alice@corp.example", q.insertedIdentity.UpstreamEmail)
	}
}

// TestApplyAutoProvision_HonorsDisplayNameClaimOverride exercises an
// upstream that ships a different display-name key. The display_name
// stored on the local account must come from the override.
func TestApplyAutoProvision_HonorsDisplayNameClaimOverride(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	idp.Config = idpConfig(nil, "", "given_name", "")

	tok := goodTokens()
	tok.DisplayName = "Alice From Override"

	if _, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if q.insertedAccount.DisplayName != "Alice From Override" {
		t.Errorf("DisplayName = %q, want %q", q.insertedAccount.DisplayName, "Alice From Override")
	}
}

// TestResolve_SyncClaims_HonorsOverrides exercises the re-login drift-sync
// path with non-default claim names. Without the override wiring, syncClaims
// would (a) try to set display_name to "" and (b) zero out upstream_email
// every re-login — both observable user-data regressions for Entra-style
// upstreams.
func TestResolve_SyncClaims_HonorsOverrides(t *testing.T) {
	q := newFakeModesQueries()
	// Existing identity bound to account 50 with stale display + email.
	q.identityErr = nil
	q.identityResult = db.AccountIdentity{
		ID:            300,
		AccountID:     50,
		UpstreamIdpID: 42,
		UpstreamIss:   "https://issuer.example/",
		UpstreamSub:   "sub-1",
		UpstreamEmail: pgtype.Text{String: "alice-old@corp.example", Valid: true},
	}
	q.accountByIDResults[50] = db.Account{ID: 50, Username: "alice", DisplayName: "Alice Old"}

	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	idp.Config = idpConfig(nil, "", "given_name", "mail")

	tok := goodTokens()
	tok.DisplayName = "Alice Override"
	tok.Email = new("alice-new@corp.example")

	if _, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil); err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if len(q.displayNameCalls) != 1 || q.displayNameCalls[0].DisplayName != "Alice Override" {
		t.Errorf("display-name update should have used override claim, got %+v", q.displayNameCalls)
	}
	if len(q.identityDataCalls) != 1 ||
		!q.identityDataCalls[0].UpstreamEmail.Valid ||
		q.identityDataCalls[0].UpstreamEmail.String != "alice-new@corp.example" {
		t.Errorf("identity data update should have used override claim, got %+v", q.identityDataCalls)
	}
}

// Sanity check the error wrapping convention used by Resolve for the
// pgx.ErrNoRows fall-through: pgx.ErrNoRows is consumed (treated as the
// "first-sight" branch), other lookup errors propagate.
func TestResolve_PropagatesUnknownLookupError(t *testing.T) {
	q := newFakeModesQueries()
	q.identityErr = errors.New("db down")
	a := &recordingAudit{}
	if _, err := federationoidc.Resolve(context.Background(), q, a, newIDP(federationoidc.ModeAutoProvision), goodTokens(), nil); err == nil {
		t.Fatal("want error to propagate")
	}
}

func TestResolverResolveIdentityRejectsDisabledExistingAccount(t *testing.T) {
	q := newFakeModesQueries()
	q.identityErr = nil
	q.identityResult = db.AccountIdentity{
		ID:            300,
		AccountID:     50,
		UpstreamIdpID: 42,
		UpstreamIss:   "https://issuer.example/",
		UpstreamSub:   "sub-1",
		UpstreamEmail: pgtype.Text{String: "old@example.com", Valid: true},
		ConfirmedAt:   pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
	q.accountByIDResults[50] = db.Account{
		ID:          50,
		Username:    "alice",
		DisplayName: "Alice Old",
		Disabled:    true,
	}
	resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)
	provider := federationoidc.Provider{
		ID:       42,
		Slug:     "test-idp",
		Protocol: "oidc",
		Mode:     federationoidc.ModeAutoProvision,
		Config:   []byte(`{"issuerUrl":"https://issuer.example/","clientId":"client","scopes":["openid"]}`),
	}

	_, err := resolver.ResolveIdentity(context.Background(), provider, *goodTokens(), federationoidc.ResolveContext{Intent: federationoidc.IntentLogin})
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "bad_credentials" {
		t.Fatalf("ResolveIdentity error = %v, want bad_credentials", err)
	}
	if len(q.displayNameCalls) != 0 || len(q.identityDataCalls) != 0 {
		t.Fatalf("disabled account claims were mutated: display=%+v identityData=%+v", q.displayNameCalls, q.identityDataCalls)
	}
}

func TestResolverLinkAllowsIdentityWithoutVerifiedEmailCapability(t *testing.T) {
	q := newFakeModesQueries()
	q.accountByIDResults[9] = db.Account{ID: 9, Username: "steam-user"}
	resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)
	provider := genericProvider(federationoidc.ModeAutoProvision)
	provider.Protocol = "steam"
	identity := *goodTokens()
	identity.Email = nil
	identity.EmailVerified = false
	identity.EmailVerificationSupported = false
	accountID := int32(9)

	outcome, err := resolver.ResolveIdentity(context.Background(), provider, identity, federationoidc.ResolveContext{
		Intent: federationoidc.IntentLink, LinkAccountID: &accountID,
	})
	if err != nil {
		t.Fatalf("Steam-like link with inapplicable email verification: %v", err)
	}
	if outcome.AccountID != accountID ||
		q.insertedIdentity.UpstreamEmail.Valid ||
		string(q.insertedIdentity.UpstreamData) != `{"providerUserId":"usr_123"}` {
		t.Fatalf("link outcome=%+v identity=%+v", outcome, q.insertedIdentity)
	}
}
func genericProvider(mode string) federationoidc.Provider {
	return federationoidc.Provider{
		ID:          42,
		Slug:        "test-idp",
		Protocol:    "oidc",
		Mode:        mode,
		AllowSignIn: true,
		Config:      []byte(`{"issuerUrl":"https://issuer.example/","clientId":"client","scopes":["openid"],"requireVerifiedEmail":true}`),
	}
}

func TestResolverResolveIdentityUsesSingleAuthoritativeIdentityLookup(t *testing.T) {
	tests := []struct {
		name     string
		existing *db.AccountIdentity
	}{
		{name: "known", existing: &db.AccountIdentity{
			ID: 300, AccountID: 50, UpstreamIdpID: 42,
			ConfirmedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
		}},
		{name: "unknown"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			q := newFakeModesQueries()
			if test.existing != nil {
				q.identityResult = *test.existing
				q.identityErr = nil
				q.accountByIDResults[test.existing.AccountID] = db.Account{ID: test.existing.AccountID, Username: "existing"}
			}
			resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)

			if _, err := resolver.ResolveIdentity(
				context.Background(),
				genericProvider(federationoidc.ModeAutoProvision),
				*goodTokens(),
				federationoidc.ResolveContext{Intent: federationoidc.IntentLogin},
			); err != nil {
				t.Fatal(err)
			}
			if q.identityCalls != 1 {
				t.Fatalf("identity lookups = %d, want one authoritative lookup", q.identityCalls)
			}
		})
	}
}

func TestResolverResolveIdentityUnknownAfterPrepareRequiresSubmittedUsername(t *testing.T) {
	q := newFakeModesQueries()
	q.identitySequence = []identityLookup{{err: pgx.ErrNoRows}}
	resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)

	_, err := resolver.ResolveIdentity(
		context.Background(),
		genericProvider(federationoidc.ModeAutoProvision),
		*goodTokens(),
		federationoidc.ResolveContext{
			Intent:               federationoidc.IntentLogin,
			RequireLocalUsername: true,
		},
	)
	if !errors.Is(err, federationoidc.ErrLocalUsernameRequired) {
		t.Fatalf("ResolveIdentity error = %v, want ErrLocalUsernameRequired", err)
	}
	if len(q.insertedAccounts) != 0 || q.insertedIdentity.AccountID != 0 {
		t.Fatalf("unknown identity race mutated storage: accounts=%+v identity=%+v", q.insertedAccounts, q.insertedIdentity)
	}
}

func TestResolverResolveIdentityUnknownAfterPrepareRequiresUsernameBeforeProvisioningGates(t *testing.T) {
	tests := []struct {
		name     string
		provider federationoidc.Provider
		identity federationoidc.VerifiedIdentity
	}{
		{
			name:     "unverified email",
			provider: genericProvider(federationoidc.ModeAutoProvision),
			identity: func() federationoidc.VerifiedIdentity {
				identity := *goodTokens()
				identity.EmailVerified = false
				return identity
			}(),
		},
		{
			name: "disallowed email domain",
			provider: federationoidc.Provider{
				ID:       42,
				Slug:     "test-idp",
				Protocol: "oidc",
				Mode:     federationoidc.ModeAutoProvision,
				Config:   []byte(`{"issuerUrl":"https://issuer.example/","clientId":"client","scopes":["openid"],"requireVerifiedEmail":true,"allowedDomains":["allowed.example"]}`),
			},
			identity: func() federationoidc.VerifiedIdentity {
				identity := *goodTokens()
				identity.Email = new("alice@outside.example")
				return identity
			}(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			q := newFakeModesQueries()
			q.identitySequence = []identityLookup{{err: pgx.ErrNoRows}}
			resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)

			_, err := resolver.ResolveIdentity(
				context.Background(),
				test.provider,
				test.identity,
				federationoidc.ResolveContext{
					Intent:               federationoidc.IntentLogin,
					RequireLocalUsername: true,
				},
			)
			if !errors.Is(err, federationoidc.ErrLocalUsernameRequired) {
				t.Fatalf("ResolveIdentity error = %v, want ErrLocalUsernameRequired", err)
			}
			if len(q.insertedAccounts) != 0 || q.insertedIdentity.AccountID != 0 {
				t.Fatalf("unknown identity race mutated storage: accounts=%+v identity=%+v", q.insertedAccounts, q.insertedIdentity)
			}
		})
	}
}

func TestResolverResolveIdentityUnknownRedirectPreservesProvisioningGateOrder(t *testing.T) {
	tests := []struct {
		name      string
		provider  federationoidc.Provider
		identity  federationoidc.VerifiedIdentity
		wantCode  string
		wantError string
		wantAudit string
	}{
		{
			name:     "unverified email before missing username claim",
			provider: genericProvider(federationoidc.ModeAutoProvision),
			identity: func() federationoidc.VerifiedIdentity {
				identity := *goodTokens()
				identity.Username = ""
				identity.EmailVerified = false
				return identity
			}(),
			wantCode:  "email_not_verified",
			wantAudit: "email_not_verified",
		},
		{
			name: "disallowed domain before missing username claim",
			provider: federationoidc.Provider{
				ID:       42,
				Slug:     "test-idp",
				Protocol: "oidc",
				Mode:     federationoidc.ModeAutoProvision,
				Config:   []byte(`{"issuerUrl":"https://issuer.example/","clientId":"client","scopes":["openid"],"requireVerifiedEmail":true,"allowedDomains":["allowed.example"],"usernameClaim":"preferred_username"}`),
			},
			identity: func() federationoidc.VerifiedIdentity {
				identity := *goodTokens()
				identity.Username = ""
				identity.Email = new("alice@outside.example")
				return identity
			}(),
			wantCode:  "invite_required",
			wantAudit: "domain_not_allowed",
		},
		{
			name: "missing configured username claim",
			provider: federationoidc.Provider{
				ID:       42,
				Slug:     "test-idp",
				Protocol: "oidc",
				Mode:     federationoidc.ModeAutoProvision,
				Config:   []byte(`{"issuerUrl":"https://issuer.example/","clientId":"client","scopes":["openid"],"requireVerifiedEmail":true,"usernameClaim":"preferred_username"}`),
			},
			identity: func() federationoidc.VerifiedIdentity {
				identity := *goodTokens()
				identity.Username = ""
				return identity
			}(),
			wantError: `federation/oidc: upstream provided no "preferred_username" claim (idp="test-idp", sub="sub-1")`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			q := newFakeModesQueries()
			q.identitySequence = []identityLookup{{err: pgx.ErrNoRows}}
			a := &recordingAudit{}
			resolver := federationoidc.NewResolver(q, a, nil)

			_, err := resolver.ResolveIdentity(
				context.Background(),
				test.provider,
				test.identity,
				federationoidc.ResolveContext{Intent: federationoidc.IntentLogin},
			)
			if errors.Is(err, federationoidc.ErrLocalUsernameRequired) {
				t.Fatalf("redirect resolution returned ErrLocalUsernameRequired: %v", err)
			}
			if test.wantCode != "" {
				if authErr := authn.AsAuthError(err); authErr == nil || authErr.Code != test.wantCode {
					t.Fatalf("ResolveIdentity error = %v, want auth code %q", err, test.wantCode)
				}
			} else if err == nil || err.Error() != test.wantError {
				t.Fatalf("ResolveIdentity error = %v, want %q", err, test.wantError)
			}
			if len(q.insertedAccounts) != 0 || q.insertedIdentity.AccountID != 0 {
				t.Fatalf("rejected redirect mutated storage: accounts=%+v identity=%+v", q.insertedAccounts, q.insertedIdentity)
			}
			if test.wantAudit != "" {
				if !a.hasFail(test.wantAudit) {
					t.Fatalf("missing %q failure audit: %+v", test.wantAudit, a.snapshot())
				}
			} else if records := a.snapshot(); len(records) != 0 {
				t.Fatalf("missing-claim operator error emitted audit: %+v", records)
			}
		})
	}
}

func TestResolverResolveIdentityUnknownRedirectUsesVerifiedUsername(t *testing.T) {
	q := newFakeModesQueries()
	q.identitySequence = []identityLookup{{err: pgx.ErrNoRows}}
	resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)
	identity := *goodTokens()
	identity.Username = "steam_76561198000000000"

	outcome, err := resolver.ResolveIdentity(
		context.Background(),
		genericProvider(federationoidc.ModeAutoProvision),
		identity,
		federationoidc.ResolveContext{Intent: federationoidc.IntentLogin},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.IsNew || len(q.insertedAccounts) != 1 || q.insertedAccounts[0].Username != identity.Username {
		t.Fatalf("outcome=%+v accounts=%+v, want auto-provisioned username %q", outcome, q.insertedAccounts, identity.Username)
	}
}

func TestResolverResolveIdentityNewlyKnownIgnoresSubmittedUsername(t *testing.T) {
	q := newFakeModesQueries()
	existing := db.AccountIdentity{
		ID:            300,
		AccountID:     50,
		UpstreamIdpID: 42,
		ConfirmedAt:   pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
	q.identitySequence = []identityLookup{{identity: existing}}
	q.accountByIDResults[50] = db.Account{ID: 50, Username: "existing"}
	resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)
	identity := *goodTokens()

	outcome, err := resolver.ResolveIdentity(
		context.Background(),
		genericProvider(federationoidc.ModeAutoProvision),
		identity,
		federationoidc.ResolveContext{
			Intent:               federationoidc.IntentLogin,
			LocalUsername:        "attacker-chosen",
			RequireLocalUsername: true,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.AccountID != 50 || outcome.IdentityID != 300 || outcome.ProviderID != 42 ||
		!outcome.Confirmed || outcome.IsNew ||
		len(outcome.AMR) != len(identity.AMR) || outcome.AMR[0] != identity.AMR[0] || outcome.AMR[1] != identity.AMR[1] {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(q.insertedAccounts) != 0 || q.insertedIdentity.AccountID != 0 {
		t.Fatalf("newly-known identity was reprovisioned: accounts=%+v identity=%+v", q.insertedAccounts, q.insertedIdentity)
	}
}

func TestResolverResolveIdentityLinkOutcome(t *testing.T) {
	q := newFakeModesQueries()
	q.accountByIDResults[9] = db.Account{ID: 9, Username: "linker"}
	resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)
	identity := *goodTokens()

	outcome, err := resolver.ResolveIdentity(
		context.Background(),
		genericProvider(federationoidc.ModeLinkOnly),
		identity,
		federationoidc.ResolveContext{Intent: federationoidc.IntentLink, LinkAccountID: new(int32(9))},
	)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.AccountID != 9 || outcome.IdentityID == 0 || outcome.ProviderID != 42 ||
		!outcome.Confirmed || outcome.IsNew ||
		len(outcome.AMR) != len(identity.AMR) || outcome.AMR[0] != identity.AMR[0] || outcome.AMR[1] != identity.AMR[1] {
		t.Fatalf("outcome = %+v", outcome)
	}
	if q.insertedIdentity.AccountID != 9 || q.confirmedIdentityID != outcome.IdentityID {
		t.Fatalf("link mutation = %+v, confirmed=%d", q.insertedIdentity, q.confirmedIdentityID)
	}
}

func TestResolverResolveIdentityInviteOutcome(t *testing.T) {
	q := newFakeModesQueries()
	q.consumeEnrollmentResult = makeInviteEnrollment("test-idp", "user", nil)
	resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)
	identity := *goodTokens()

	outcome, err := resolver.ResolveIdentity(
		context.Background(),
		genericProvider(federationoidc.ModeInviteOnly),
		identity,
		federationoidc.ResolveContext{Intent: federationoidc.IntentInvite, EnrollmentToken: "invite-token"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.AccountID == 0 || outcome.IdentityID == 0 || outcome.ProviderID != 42 ||
		outcome.Confirmed || !outcome.IsNew || !outcome.OfferLocalSignin ||
		len(outcome.AMR) != len(identity.AMR) || outcome.AMR[0] != identity.AMR[0] || outcome.AMR[1] != identity.AMR[1] {
		t.Fatalf("outcome = %+v", outcome)
	}
}

func TestResolverLoginModeDriftToInviteOnlyRejectsWithAudit(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	resolver := federationoidc.NewResolver(q, a, nil)

	_, err := resolver.ResolveIdentity(
		context.Background(),
		genericProvider(federationoidc.ModeInviteOnly),
		*goodTokens(),
		federationoidc.ResolveContext{Intent: federationoidc.IntentLogin},
	)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "invite_required" {
		t.Fatalf("ResolveIdentity error = %v, want invite_required", err)
	}
	if !a.hasFail("no_account_invite_only") {
		t.Fatalf("audit records = %+v, want no_account_invite_only", a.snapshot())
	}
	if len(q.insertedAccounts) != 0 || q.insertedIdentity.AccountID != 0 {
		t.Fatalf("mode drift mutated storage: accounts=%+v identity=%+v", q.insertedAccounts, q.insertedIdentity)
	}
}

func TestResolverAttachInviteIdentityOnRequireLocal(t *testing.T) {
	// First trigger: the invitation demands a local credential.
	q := newFakeModesQueries()
	invite := makeInviteEnrollment("test-idp", "user", nil)
	invite.RequireLocalCredential = true
	q.enrollmentByToken = invite
	a := &recordingAudit{}
	resolver := federationoidc.NewResolver(q, a, nil)

	outcome, err := resolver.ResolveIdentity(
		context.Background(),
		genericProvider(federationoidc.ModeInviteOnly),
		*goodTokens(),
		federationoidc.ResolveContext{Intent: federationoidc.IntentInvite, EnrollmentToken: invite.Token, BrowserDigest: "browser-digest"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Enrollment == nil || outcome.Enrollment.Token != invite.Token ||
		outcome.Enrollment.Intent != "invite" || outcome.AccountID != 0 || outcome.IdentityID != 0 {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(q.attachCalls) != 1 || q.attachCalls[0].Token != invite.Token ||
		!q.attachCalls[0].FederatedUpstreamIdpSlug.Valid || q.attachCalls[0].FederatedUpstreamIdpSlug.String != "test-idp" ||
		q.attachCalls[0].FederatedBrowserDigest.String != "browser-digest" {
		t.Fatalf("attach calls = %+v", q.attachCalls)
	}
	if !a.hasEvent("identity_verified") {
		t.Fatalf("audit records = %+v, want identity_verified", a.snapshot())
	}
	// The invite is not consumed on the snapshot path.
	if len(q.consumedTokens) != 0 {
		t.Fatalf("snapshot path consumed tokens = %v", q.consumedTokens)
	}
}

func TestResolverAttachInviteIdentityWhenProviderSignInOff(t *testing.T) {
	// Second trigger: the provider has sign-in off, the invitation does not
	// ask for a local credential.
	q := newFakeModesQueries()
	q.enrollmentByToken = makeInviteEnrollment("test-idp", "user", nil)
	resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)
	provider := genericProvider(federationoidc.ModeInviteOnly)
	provider.AllowSignIn = false

	outcome, err := resolver.ResolveIdentity(
		context.Background(),
		provider,
		*goodTokens(),
		federationoidc.ResolveContext{Intent: federationoidc.IntentInvite, EnrollmentToken: q.enrollmentByToken.Token, BrowserDigest: "browser-digest"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Enrollment == nil || outcome.Enrollment.Token != q.enrollmentByToken.Token {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(q.attachCalls) != 1 {
		t.Fatalf("attach calls = %d, want 1", len(q.attachCalls))
	}
}

// An (iss, sub) already bound to an account must refuse the snapshot write:
// attaching anyway would walk the invitee into someone else's account at
// completion.
func TestResolverAttachInviteIdentityConflictRefuses(t *testing.T) {
	q := newFakeModesQueries()
	invite := makeInviteEnrollment("test-idp", "user", nil)
	invite.RequireLocalCredential = true
	q.enrollmentByToken = invite
	q.identityErr = nil
	q.identityResult = db.AccountIdentity{
		ID: 300, AccountID: 9, UpstreamIdpID: 42,
		UpstreamIss: "https://issuer.example/", UpstreamSub: "sub-1",
		ConfirmedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
	a := &recordingAudit{}
	resolver := federationoidc.NewResolver(q, a, nil)

	_, err := resolver.ResolveIdentity(
		context.Background(),
		genericProvider(federationoidc.ModeInviteOnly),
		*goodTokens(),
		federationoidc.ResolveContext{Intent: federationoidc.IntentInvite, EnrollmentToken: invite.Token, BrowserDigest: "browser-digest"},
	)
	ae := authn.AsAuthError(err)
	if ae == nil || ae.Code != "federation_identity_conflict" {
		t.Fatalf("ResolveIdentity error = %v, want federation_identity_conflict", err)
	}
	if len(q.attachCalls) != 0 {
		t.Fatalf("conflict attached snapshot anyway: %+v", q.attachCalls)
	}
	if len(q.consumedTokens) != 0 {
		t.Fatalf("conflict consumed tokens = %v", q.consumedTokens)
	}
	if !a.hasFail("identity_conflict") {
		t.Fatalf("audit records = %+v, want identity_conflict fail", a.snapshot())
	}
}

func TestResolverInviteWithoutRequireLocalStillProvisions(t *testing.T) {
	// Neither trigger: the classic immediate-provision path runs.
	q := newFakeModesQueries()
	q.consumeEnrollmentResult = makeInviteEnrollment("test-idp", "user", nil)
	q.enrollmentByToken = q.consumeEnrollmentResult
	resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)

	outcome, err := resolver.ResolveIdentity(
		context.Background(),
		genericProvider(federationoidc.ModeInviteOnly),
		*goodTokens(),
		federationoidc.ResolveContext{Intent: federationoidc.IntentInvite, EnrollmentToken: q.consumeEnrollmentResult.Token},
	)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Enrollment != nil || outcome.AccountID == 0 || !outcome.OfferLocalSignin {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(q.attachCalls) != 0 || len(q.consumedTokens) != 1 {
		t.Fatalf("attach=%d consumed=%v, want 0/1", len(q.attachCalls), q.consumedTokens)
	}
}

// A failed requirement pre-read must fail closed: guessing "not required"
// would provision the account with no local credential — exactly what the
// requirement exists to prevent.
func TestResolverInviteRequirementReadFailsClosed(t *testing.T) {
	q := newFakeModesQueries()
	q.enrollmentByToken = makeInviteEnrollment("test-idp", "user", nil)
	q.enrollmentByTokenErr = errors.New("database unavailable")
	resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)

	_, err := resolver.ResolveIdentity(
		context.Background(),
		genericProvider(federationoidc.ModeInviteOnly),
		*goodTokens(),
		federationoidc.ResolveContext{Intent: federationoidc.IntentInvite, EnrollmentToken: q.enrollmentByToken.Token, BrowserDigest: "browser-digest"},
	)
	if err == nil {
		t.Fatal("ResolveIdentity succeeded with an unreadable requirement")
	}
	if len(q.consumedTokens) != 0 || len(q.insertedAccounts) != 0 {
		t.Fatalf("failed pre-read mutated storage: consumed=%v accounts=%d", q.consumedTokens, len(q.insertedAccounts))
	}
}

func TestResolverLinkExistingSameAccountRemainsConflict(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		name := "pending"
		confirmedAt := pgtype.Timestamptz{}
		if confirmed {
			name = "confirmed"
			confirmedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		}
		t.Run(name, func(t *testing.T) {
			q := newFakeModesQueries()
			q.identityErr = nil
			q.identityResult = db.AccountIdentity{
				ID: 300, AccountID: 9, UpstreamIdpID: 42,
				UpstreamIss: "https://issuer.example/", UpstreamSub: "sub-1",
				ConfirmedAt: confirmedAt,
			}
			a := &recordingAudit{}
			resolver := federationoidc.NewResolver(q, a, nil)

			_, err := resolver.ResolveIdentity(
				context.Background(),
				genericProvider(federationoidc.ModeAutoProvision),
				*goodTokens(),
				federationoidc.ResolveContext{Intent: federationoidc.IntentLink, LinkAccountID: new(int32(9))},
			)
			if reason, ok := federationoidc.FailureReasonOf(err); !ok || reason != federationoidc.FailureLinkConflict {
				t.Fatalf("ResolveIdentity error = %v, reason = %q", err, reason)
			}
			if ae := authn.AsAuthError(err); ae == nil || ae.Code != "federation_state_invalid" {
				t.Fatalf("public error = %v, want federation_state_invalid", err)
			}
			if q.confirmedIdentityID != 0 || q.insertedIdentity.AccountID != 0 {
				t.Fatalf("same-account conflict mutated identity: inserted=%+v confirmed=%d", q.insertedIdentity, q.confirmedIdentityID)
			}
			if findEvent(a.snapshot(), audit.EventLink) != nil {
				t.Fatalf("same-account conflict emitted link success: %+v", a.snapshot())
			}
		})
	}
}

func TestResolverAuthoritativeExistingIdentityAuditParity(t *testing.T) {
	tests := []struct {
		name        string
		existing    db.AccountIdentity
		account     db.Account
		wantCode    string
		wantEvent   string
		wantReason  string
		wantAccount int32
	}{
		{
			name: "confirmed existing emits use",
			existing: db.AccountIdentity{
				ID: 300, AccountID: 50, UpstreamIdpID: 42,
				ConfirmedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
			},
			account:   db.Account{ID: 50, Username: "existing"},
			wantEvent: audit.EventUse, wantAccount: 50,
		},
		{
			name: "provider mismatch emits failure",
			existing: db.AccountIdentity{
				ID: 300, AccountID: 50, UpstreamIdpID: 99,
				ConfirmedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
			},
			account:  db.Account{ID: 50, Username: "existing"},
			wantCode: "federation_state_invalid", wantEvent: audit.EventFail,
			wantReason: "idp_mismatch_relogin", wantAccount: 50,
		},
		{
			name: "disabled account emits failure",
			existing: db.AccountIdentity{
				ID: 300, AccountID: 50, UpstreamIdpID: 42,
				ConfirmedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
			},
			account:  db.Account{ID: 50, Username: "existing", Disabled: true},
			wantCode: "bad_credentials", wantEvent: audit.EventFail,
			wantReason: "account_disabled", wantAccount: 50,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			q := newFakeModesQueries()
			q.identitySequence = []identityLookup{{identity: test.existing}}
			q.accountByIDResults[test.account.ID] = test.account
			a := &recordingAudit{}
			resolver := federationoidc.NewResolver(q, a, nil)

			_, err := resolver.ResolveIdentity(
				context.Background(),
				genericProvider(federationoidc.ModeAutoProvision),
				*goodTokens(),
				federationoidc.ResolveContext{Intent: federationoidc.IntentLogin},
			)
			if test.wantCode == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if ae := authn.AsAuthError(err); ae == nil || ae.Code != test.wantCode {
				t.Fatalf("public error = %v, want %s", err, test.wantCode)
			}
			records := a.snapshot()
			// Absorption (when the upstream email is verified) adds an
			// email/verified row first; the federation record under test is
			// the last one.
			if len(records) < 1 {
				t.Fatalf("audit records = %+v", records)
			}
			record := records[len(records)-1]
			if record.Event != test.wantEvent || record.AccountID == nil || *record.AccountID != test.wantAccount {
				t.Fatalf("audit record = %+v", record)
			}
			if test.wantReason == "" {
				if _, exists := record.Detail["reason"]; exists {
					t.Fatalf("success audit has failure reason: %+v", record.Detail)
				}
			} else if record.Detail["reason"] != test.wantReason {
				t.Fatalf("audit reason = %v, want %q", record.Detail["reason"], test.wantReason)
			}
		})
	}
}

func TestResolverUseAuditMarksOnlyUserInfoFallback(t *testing.T) {
	for _, test := range []struct {
		name         string
		fallback     bool
		wantFallback bool
	}{
		{name: "ID token"},
		{name: "userinfo fallback", fallback: true, wantFallback: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			q := newFakeModesQueries()
			q.identityErr = nil
			q.identityResult = db.AccountIdentity{
				ID: 300, AccountID: 50, UpstreamIdpID: 42,
				ConfirmedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
			}
			q.accountByIDResults[50] = db.Account{ID: 50, Username: "existing"}
			a := &recordingAudit{}
			resolver := federationoidc.NewResolver(q, a, nil)
			identity := *goodTokens()
			identity.UserInfoFallback = test.fallback

			if _, err := resolver.ResolveIdentity(context.Background(), genericProvider(federationoidc.ModeAutoProvision), identity, federationoidc.ResolveContext{Intent: federationoidc.IntentLogin}); err != nil {
				t.Fatal(err)
			}
			record := findEvent(a.snapshot(), audit.EventUse)
			if record == nil {
				t.Fatal("missing federation use audit")
			}
			fallback, present := record.Detail["fallback"]
			if present != test.wantFallback || present && fallback != "userinfo" {
				t.Fatalf("fallback detail = %v, present=%v", fallback, present)
			}
		})
	}
}

func TestResolverLinkInfrastructureFailuresAreOpaqueAndClassified(t *testing.T) {

	tests := []struct {
		name  string
		setup func(*fakeModesQueries)
	}{
		{
			name: "identity lookup",
			setup: func(q *fakeModesQueries) {
				q.identityErr = errors.New("database-secret: identity lookup")
			},
		},
		{
			name: "account lookup",
			setup: func(q *fakeModesQueries) {
				q.accountByIDErr = errors.New("database-secret: account lookup")
			},
		},
		{
			name: "disabled account",
			setup: func(q *fakeModesQueries) {
				q.accountByIDResults[9] = db.Account{ID: 9, Disabled: true}
			},
		},
		{
			name: "identity insert",
			setup: func(q *fakeModesQueries) {
				q.accountByIDResults[9] = db.Account{ID: 9}
				q.insertIdentityErr = errors.New("database-secret: identity insert")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			q := newFakeModesQueries()
			test.setup(q)
			resolver := federationoidc.NewResolver(q, &recordingAudit{}, nil)

			_, err := resolver.ResolveIdentity(
				context.Background(),
				genericProvider(federationoidc.ModeAutoProvision),
				*goodTokens(),
				federationoidc.ResolveContext{Intent: federationoidc.IntentLink, LinkAccountID: new(int32(9))},
			)
			if reason, ok := federationoidc.FailureReasonOf(err); !ok || reason != federationoidc.FailureLinkInsert {
				t.Fatalf("ResolveIdentity error = %v, reason = %q", err, reason)
			}
			if ae := authn.AsAuthError(err); ae == nil || ae.Code != "federation_state_invalid" {
				t.Fatalf("public error = %v, want federation_state_invalid", err)
			}
			if err.Error() != "federation flow failed" {
				t.Fatalf("error leaked infrastructure detail: %v", err)
			}
		})
	}
}

func TestResolverLinkConfirmationFailureRemainsSuccessful(t *testing.T) {
	q := newFakeModesQueries()
	q.accountByIDResults[9] = db.Account{ID: 9}
	q.confirmIdentityErr = errors.New("database-secret: confirmation")
	a := &recordingAudit{}
	resolver := federationoidc.NewResolver(q, a, nil)

	outcome, err := resolver.ResolveIdentity(
		context.Background(),
		genericProvider(federationoidc.ModeAutoProvision),
		*goodTokens(),
		federationoidc.ResolveContext{Intent: federationoidc.IntentLink, LinkAccountID: new(int32(9))},
	)
	if err != nil {
		t.Fatalf("confirmation failure rejected inserted link: %v", err)
	}
	if outcome.AccountID != 9 || outcome.IdentityID == 0 || outcome.ProviderID != 42 || outcome.Confirmed {
		t.Fatalf("outcome = %+v, want successful pending link", outcome)
	}
	if q.insertedIdentity.AccountID != 9 || q.confirmedIdentityID != outcome.IdentityID {
		t.Fatalf("link mutation = %+v, confirmation attempt=%d", q.insertedIdentity, q.confirmedIdentityID)
	}
	record := findEvent(a.snapshot(), audit.EventLink)
	if record == nil || record.AccountID == nil || *record.AccountID != 9 {
		t.Fatalf("link audit = %+v", a.snapshot())
	}
}

// An upstream display name is held to the local rule before it is stored:
// control characters are dropped and the name is cut to 128 bytes, on sign-in
// sync and on a new account alike. A name with nothing printable left falls
// back as an empty claim does.
func TestResolve_UpstreamDisplayNameIsCleaned(t *testing.T) {
	evil := "Alice Admin\u0007\x1b[2K" + strings.Repeat("A", 300)

	t.Run("sync", func(t *testing.T) {
		q := newFakeModesQueries()
		q.identityErr = nil
		q.identityResult = db.AccountIdentity{
			ID: 300, AccountID: 50, UpstreamIdpID: 42,
			UpstreamIss: "https://issuer.example/", UpstreamSub: "sub-1",
			ConfirmedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
		}
		q.accountByIDResults[50] = db.Account{ID: 50, Username: "mallory", DisplayName: "Renamed"}
		tok := goodTokens()
		tok.DisplayName = evil
		if _, err := federationoidc.Resolve(context.Background(), q, &recordingAudit{}, newIDP(federationoidc.ModeAutoProvision), tok, nil); err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if len(q.displayNameCalls) != 1 {
			t.Fatalf("want 1 UpdateAccountDisplayName call, got %d", len(q.displayNameCalls))
		}
		if got := q.displayNameCalls[0].DisplayName; acctpkg.ValidateDisplayName(got) != nil || !strings.HasPrefix(got, "Alice Admin[2K") {
			t.Fatalf("stored display name %q fails the local rule", got)
		}
		if tok.DisplayName != evil {
			t.Fatal("Resolve changed the caller's identity")
		}
	})

	t.Run("new account", func(t *testing.T) {
		q := newFakeModesQueries()
		tok := goodTokens()
		tok.DisplayName = evil
		if _, err := federationoidc.Resolve(context.Background(), q, &recordingAudit{}, newIDP(federationoidc.ModeAutoProvision), tok, nil); err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if got := q.insertedAccount.DisplayName; acctpkg.ValidateDisplayName(got) != nil {
			t.Fatalf("new account display name %q fails the local rule", got)
		}
	})

	t.Run("nothing printable", func(t *testing.T) {
		q := newFakeModesQueries()
		tok := goodTokens()
		tok.DisplayName = "\x07\x1b\u0085"
		if _, err := federationoidc.Resolve(context.Background(), q, &recordingAudit{}, newIDP(federationoidc.ModeAutoProvision), tok, nil); err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if got := q.insertedAccount.DisplayName; got != "alice" {
			t.Fatalf("display name = %q, want the username fallback", got)
		}
	})
}
