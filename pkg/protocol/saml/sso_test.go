package saml

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	crewjam "github.com/crewjam/saml"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/appaccess"
	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
)

// ---------------------------------------------------------------------------
// Test harness: a fake db.Querier covering the SSO orchestration path, plus a
// recording audit writer. The IdP is wired with a real in-memory KV and a real
// authn.RateLimiter so the replay/rate-limit logic is exercised for real.
// ---------------------------------------------------------------------------

// fakeSSOQueries serves the SSO handler's full query surface from memory. It
// embeds db.Querier (nil) so any UNimplemented method panics — the desired
// "this test exercised an unexpected query" signal.
type fakeSSOQueries struct {
	db.Querier

	sp        db.SamlSp
	spErr     error
	acs       []db.SamlSpAc
	spKeys    []db.SamlSpKey
	idpKeys   []db.SigningKey
	authTime  time.Time
	subjectID string // pre-seeded stable NameID; "" => mint-on-first-use

	mu              sync.Mutex
	insertedSession []db.InsertSAMLSessionParams
	upsertedConsent []db.UpsertSAMLConsentParams // ack rows written by the resume path
	mintedSubject   map[int64]string             // spID -> minted NameID (persisted across calls)

	// denied and authzErr drive the injected live app-policy authorizer.
	denied   bool
	authzErr error

	// groupSlugs become exposed matching rule groups in the fake decision.
	groupSlugs []string

	// noConsent, when true, makes HasSAMLConsent report no advisory SAML ack so
	// the consent gate redirects. Zero-value (false) → "consented", so every
	// pre-existing issuance test is unaffected by the gate. consentErr forces a
	// HasSAMLConsent error (fail-closed → 500).
	noConsent  bool
	consentErr error
}

type fakeSAMLAuthorizer struct {
	q        *fakeSSOQueries
	decision *appaccess.Decision
}

func (f *fakeSAMLAuthorizer) EvaluateSAML(_ context.Context, _ int32, _ int64) (appaccess.Decision, error) {
	if f.decision != nil {
		return *f.decision, nil
	}
	if f.q.authzErr != nil {
		return appaccess.Decision{}, f.q.authzErr
	}
	if f.q.denied {
		return appaccess.Decision{Source: appaccess.SourceManualDeny}, nil
	}
	matches := make([]appaccess.GroupMatch, 0, len(f.q.groupSlugs))
	for index, slug := range f.q.groupSlugs {
		matches = append(matches, appaccess.GroupMatch{ID: int32(index + 1), Slug: slug, Exposed: true, Matched: true})
	}
	return appaccess.Decision{Allowed: true, Source: appaccess.SourceOpen, MatchingRuleGroups: matches}, nil
}

// errStubPredicate is injected via fakeSSOQueries.authzErr to exercise the
// fail-closed path of the app-policy access gate.
var errStubPredicate = errors.New("saml: injected predicate error")

func (f *fakeSSOQueries) GetAccountPrimaryEmail(_ context.Context, _ int32) (string, error) {
	return "", pgx.ErrNoRows
}

func (f *fakeSSOQueries) GetSAMLSPByEntityID(_ context.Context, entityID string) (db.SamlSp, error) {
	if f.spErr != nil {
		return db.SamlSp{}, f.spErr
	}
	if entityID == f.sp.EntityID {
		return f.sp, nil
	}
	return db.SamlSp{}, pgx.ErrNoRows
}

// GetSAMLSPByID backs the consent-resume path (HandleConsentResume looks the SP
// up by the stashed SPID). Returns the harness SP when the id matches, else
// pgx.ErrNoRows.
func (f *fakeSSOQueries) GetSAMLSPByID(_ context.Context, id int64) (db.SamlSp, error) {
	if id == f.sp.ID {
		return f.sp, nil
	}
	return db.SamlSp{}, pgx.ErrNoRows
}

// HasSAMLConsent default reports "consented" so pre-existing issuance tests are
// unaffected; noConsent=true exercises the gate (see consent_saml_test.go for the
// shared definition — it lives there alongside the gate tests).

// UpsertSAMLConsent records the advisory acknowledgement written by the
// consent-resume path.
func (f *fakeSSOQueries) UpsertSAMLConsent(_ context.Context, arg db.UpsertSAMLConsentParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upsertedConsent = append(f.upsertedConsent, arg)
	return nil
}

func (f *fakeSSOQueries) consents() []db.UpsertSAMLConsentParams {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]db.UpsertSAMLConsentParams(nil), f.upsertedConsent...)
}

func (f *fakeSSOQueries) ListSAMLSPACSEndpoints(_ context.Context, spID int64) ([]db.SamlSpAc, error) {
	return f.acs, nil
}

func (f *fakeSSOQueries) ListSAMLSPKeys(_ context.Context, _ db.ListSAMLSPKeysParams) ([]db.SamlSpKey, error) {
	return f.spKeys, nil
}

func (f *fakeSSOQueries) ListPublishableSigningKeys(context.Context) ([]db.SigningKey, error) {
	return f.idpKeys, nil
}

func (f *fakeSSOQueries) GetSession(_ context.Context, _ string) (db.Session, error) {
	return db.Session{AuthTime: pgtype.Timestamptz{Time: f.authTime, Valid: true}}, nil
}

func (f *fakeSSOQueries) GetSAMLSubjectID(_ context.Context, arg db.GetSAMLSubjectIDParams) (db.SamlSubjectID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.subjectID != "" {
		return db.SamlSubjectID{AccountID: arg.AccountID, SpID: arg.SpID, NameID: f.subjectID}, nil
	}
	if nid, ok := f.mintedSubject[arg.SpID]; ok {
		return db.SamlSubjectID{AccountID: arg.AccountID, SpID: arg.SpID, NameID: nid}, nil
	}
	return db.SamlSubjectID{}, pgx.ErrNoRows
}

func (f *fakeSSOQueries) InsertSAMLSubjectID(_ context.Context, arg db.InsertSAMLSubjectIDParams) (db.SamlSubjectID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mintedSubject == nil {
		f.mintedSubject = map[int64]string{}
	}
	// Emulate ON CONFLICT DO NOTHING/keep-existing: first writer wins.
	if existing, ok := f.mintedSubject[arg.SpID]; ok {
		return db.SamlSubjectID{AccountID: arg.AccountID, SpID: arg.SpID, NameID: existing}, nil
	}
	f.mintedSubject[arg.SpID] = arg.NameID
	return db.SamlSubjectID{AccountID: arg.AccountID, SpID: arg.SpID, NameID: arg.NameID}, nil
}

func (f *fakeSSOQueries) InsertSAMLSession(_ context.Context, arg db.InsertSAMLSessionParams) (db.SamlSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.insertedSession = append(f.insertedSession, arg)
	return db.SamlSession{SessionID: arg.SessionID, SpID: arg.SpID, NameID: arg.NameID, SessionIndex: arg.SessionIndex}, nil
}

func (f *fakeSSOQueries) sessions() []db.InsertSAMLSessionParams {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]db.InsertSAMLSessionParams(nil), f.insertedSession...)
}

// recordingAudit captures audit records for assertion.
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

func (r *recordingAudit) all() []audit.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]audit.Record(nil), r.records...)
}

// ssoHarness bundles the IdP under test with its recording dependencies.
type ssoHarness struct {
	idp     *IdP
	q       *fakeSSOQueries
	auditW  *recordingAudit
	idpCert *x509.Certificate // the IdP signing cert (for verifying our Response)
	spKey   *rsa.PrivateKey   // the SP's signing key (to sign AuthnRequests)
}

func newSSOHarness(t *testing.T, sp db.SamlSp) *ssoHarness {
	t.Helper()

	idpRow, _, idpCert := testSAMLSigningKeyRow(t)
	spKey, spCertPEM := testSPKey(t)

	q := &fakeSSOQueries{
		sp:       sp,
		acs:      []db.SamlSpAc{{SpID: sp.ID, Idx: 0, Binding: crewjam.HTTPPostBinding, Location: testACSURL, IsDefault: true}},
		spKeys:   []db.SamlSpKey{{ID: 1, SpID: sp.ID, Use: "signing", CertPem: spCertPEM, NotAfter: pgtype.Timestamptz{Time: time.Now().Add(24 * time.Hour), Valid: true}}},
		idpKeys:  []db.SigningKey{idpRow},
		authTime: time.Now().Add(-time.Minute),
	}

	cfg := &configx.Config{PublicOrigins: []string{testIdPOrigin}}
	idp := &IdP{
		cfg:     cfg,
		queries: q,
		kv:      kv.NewMemoryStore(),
		audit:   &recordingAudit{},
		rl:      authn.NewRateLimiter(),
		keys:    newSAMLKeyCache(q, samlTestDEKs),
		access:  &fakeSAMLAuthorizer{q: q},
	}
	auditW := idp.audit.(*recordingAudit)

	return &ssoHarness{idp: idp, q: q, auditW: auditW, idpCert: idpCert, spKey: spKey}
}

// ssoSP returns a default SP for SSO tests: requires signed AuthnRequests, GHES
// attribute map, persistent NameID.
func ssoSP() db.SamlSp {
	return db.SamlSp{
		ID:                        7,
		EntityID:                  testSPEntityID,
		NameIDFormat:              "urn:oasis:names:tc:SAML:1.1:nameid-format:persistent",
		AttributeMap:              ghesDefaultAttributeMap(),
		RequireSignedAuthnRequest: true,
	}
}

// signedSSORequest builds a signed redirect-binding AuthnRequest GET request and
// attaches an authenticated session to its context.
func (h *ssoHarness) request(t *testing.T, id string, sess *authn.Session, opts ...func(*authnReqOpts)) *http.Request {
	t.Helper()
	o := authnReqOpts{
		id:          id,
		destination: testSSOURL,
		acsURL:      testACSURL,
		sign:        true,
		signKey:     h.spKey,
	}
	for _, fn := range opts {
		fn(&o)
	}
	req := buildAuthnRedirect(t, o)
	req.RemoteAddr = "203.0.113.7:54321"
	req.Header = http.Header{"User-Agent": []string{"test-agent/1.0"}}
	if sess != nil {
		req = req.WithContext(authn.WithSession(req.Context(), sess))
	}
	return req
}

// liveSession builds an authenticated session for the given account.
func liveSession(acct *db.Account) *authn.Session {
	return &authn.Session{
		Account: acct,
		Data: &authn.SessionData{
			SessionID: "sess-abc",
			AccountID: acct.ID,
		},
	}
}

func testAccount() *db.Account {
	return &db.Account{
		ID:       42,
		Username: "octocat",
		Role:     "user",
	}
}

// formActionRe extracts the form action URL and the SAMLResponse hidden input
// from an auto-POST page.
var (
	formActionRe   = regexp.MustCompile(`<form method="post" action="([^"]*)">`)
	samlResponseRe = regexp.MustCompile(`name="SAMLResponse" value="([^"]*)"`)
	relayStateRe   = regexp.MustCompile(`name="RelayState" value="([^"]*)"`)
)

func decodeAutoPost(t *testing.T, body string) (action string, samlResponse []byte) {
	t.Helper()
	am := formActionRe.FindStringSubmatch(body)
	if am == nil {
		t.Fatalf("no form action found in auto-POST body:\n%s", body)
	}
	sm := samlResponseRe.FindStringSubmatch(body)
	if sm == nil {
		t.Fatalf("no SAMLResponse input found in auto-POST body:\n%s", body)
	}
	// html/template escapes & as &amp; etc.; the base64 alphabet has none of
	// those, but unescape defensively in case padding/whitespace appears.
	b64 := strings.ReplaceAll(sm[1], "&#43;", "+")
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode SAMLResponse base64 %q: %v", b64, err)
	}
	return am[1], raw
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestSSONoSessionRedirectsToLogin(t *testing.T) {
	h := newSSOHarness(t, ssoSP())
	req := h.request(t, "_sso-nosession", nil) // no session
	rec := httptest.NewRecorder()

	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302; body=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	wantPrefix := testIdPOrigin + "/login?return_to="
	if !strings.HasPrefix(loc, wantPrefix) {
		t.Fatalf("Location = %q, want prefix %q", loc, wantPrefix)
	}
	// The return_to must point back at our own SSO endpoint, not the SP.
	rt := strings.TrimPrefix(loc, wantPrefix)
	decoded, err := url.QueryUnescape(rt)
	if err != nil {
		t.Fatalf("unescape return_to: %v", err)
	}
	if !strings.HasPrefix(decoded, testSSOURL) {
		t.Errorf("return_to = %q, want it to start with %q", decoded, testSSOURL)
	}
}

func TestSSODisabledSentinelRedirectsToLogin(t *testing.T) {
	h := newSSOHarness(t, ssoSP())

	// Two flavours of the disabled sentinel must both bounce to login WITHOUT
	// panicking on a sess.Data deref.
	cases := []struct {
		name string
		sess *authn.Session
	}{
		{
			name: "nil Data sentinel",
			sess: &authn.Session{Account: testAccount(), Data: nil},
		},
		{
			name: "Account.Disabled",
			sess: func() *authn.Session {
				a := testAccount()
				a.Disabled = true
				return &authn.Session{Account: a, Data: &authn.SessionData{SessionID: "x", AccountID: a.ID}}
			}(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := h.request(t, "_sso-disabled-"+tc.name, tc.sess)
			rec := httptest.NewRecorder()
			h.idp.HandleSSO(rec, req) // must not panic
			if rec.Code != http.StatusFound {
				t.Fatalf("status = %d, want 302 login bounce; body=%s", rec.Code, rec.Body.String())
			}
			if !strings.HasPrefix(rec.Header().Get("Location"), testIdPOrigin+"/login?return_to=") {
				t.Fatalf("Location = %q, want login bounce", rec.Header().Get("Location"))
			}
		})
	}
}

func TestSSOIsPassiveNoSessionNoPassiveResponse(t *testing.T) {
	h := newSSOHarness(t, ssoSP())
	req := h.request(t, "_sso-passive", nil, func(o *authnReqOpts) {
		o.isPassive = true
	})
	rec := httptest.NewRecorder()

	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 NoPassive POST; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	action, respXML := decodeAutoPost(t, rec.Body.String())
	if action != testACSURL {
		t.Errorf("form action = %q, want ACS %q", action, testACSURL)
	}

	// The NoPassive Response is signed by buildStatusResponse; reparse the wire
	// bytes and verify the Response signature (mirrors TestSSOHappyPath) so the
	// status-response signing path is actually exercised end-to-end.
	doc, err := parseXMLSecure(respXML)
	if err != nil {
		t.Fatalf("parseXMLSecure(respXML): %v", err)
	}
	responseEl := doc.Root()
	if responseEl == nil || responseEl.Tag != "Response" {
		t.Fatalf("root element is not Response: %+v", responseEl)
	}
	if err := verifyElementSignature(responseEl, h.idpCert); err != nil {
		t.Errorf("NoPassive Response signature did not verify: %v", err)
	}

	var resp crewjam.Response
	if err := xml.Unmarshal(respXML, &resp); err != nil {
		t.Fatalf("unmarshal NoPassive Response: %v", err)
	}
	if resp.Assertion != nil {
		t.Error("NoPassive Response must NOT carry an Assertion")
	}
	if resp.Status.StatusCode.Value != statusResponder {
		t.Errorf("top StatusCode = %q, want %q", resp.Status.StatusCode.Value, statusResponder)
	}
	if resp.Status.StatusCode.StatusCode == nil || resp.Status.StatusCode.StatusCode.Value != statusNoPassive {
		t.Errorf("sub StatusCode = %+v, want %q", resp.Status.StatusCode.StatusCode, statusNoPassive)
	}
	if resp.InResponseTo != "_sso-passive" {
		t.Errorf("InResponseTo = %q, want _sso-passive", resp.InResponseTo)
	}
}

func TestSSOHappyPath(t *testing.T) {
	h := newSSOHarness(t, ssoSP())
	acct := testAccount()
	sess := liveSession(acct)
	req := h.request(t, "_sso-happy", sess, func(o *authnReqOpts) {
		o.relayState = "relay-123"
		o.hasRelay = true
	})
	rec := httptest.NewRecorder()

	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	action, respXML := decodeAutoPost(t, body)
	if action != testACSURL {
		t.Errorf("form action = %q, want %q", action, testACSURL)
	}
	if !relayStateRe.MatchString(body) {
		t.Error("expected a RelayState hidden input in the auto-POST form")
	}

	// (a) Our own verifier accepts BOTH the Response and the embedded Assertion
	// after reparsing the wire bytes (signElement output must round-trip first).
	doc, err := parseXMLSecure(respXML)
	if err != nil {
		t.Fatalf("parseXMLSecure(respXML): %v", err)
	}
	responseEl := doc.Root()
	if responseEl == nil || responseEl.Tag != "Response" {
		t.Fatalf("root element is not Response: %+v", responseEl)
	}
	if err := verifyElementSignature(responseEl, h.idpCert); err != nil {
		t.Errorf("Response signature did not verify: %v", err)
	}
	assertionEl := childByLocalName(responseEl, "Assertion")
	if assertionEl == nil {
		t.Fatal("no Assertion child in happy-path Response")
	}
	if err := verifyElementSignature(assertionEl, h.idpCert); err != nil {
		t.Errorf("Assertion signature did not verify: %v", err)
	}

	// (b) crewjam SP-side parse accepts the Response and recovers the NameID.
	idpMetaXML, err := h.idp.idpMetadata(context.Background())
	if err != nil {
		t.Fatalf("idpMetadata: %v", err)
	}
	var idpED crewjam.EntityDescriptor
	if err := xml.Unmarshal(idpMetaXML, &idpED); err != nil {
		t.Fatalf("unmarshal IdP metadata: %v", err)
	}
	acsParsed, _ := url.Parse(testACSURL)
	spProvider := crewjam.ServiceProvider{
		EntityID:    testSPEntityID,
		AcsURL:      *acsParsed,
		IDPMetadata: &idpED,
	}
	assertion, err := spProvider.ParseXMLResponse(respXML, []string{"_sso-happy"}, *acsParsed)
	if err != nil {
		t.Fatalf("crewjam ParseXMLResponse rejected our Response: %v", err)
	}
	if assertion.Subject == nil || assertion.Subject.NameID == nil {
		t.Fatal("parsed assertion has no Subject/NameID")
	}
	firstNameID := assertion.Subject.NameID.Value
	if firstNameID == "" {
		t.Fatal("NameID is empty")
	}

	// (c) a saml_session row was persisted.
	rows := h.q.sessions()
	if len(rows) != 1 {
		t.Fatalf("saml_session rows = %d, want 1", len(rows))
	}
	if rows[0].SessionID != "sess-abc" || rows[0].SpID != 7 || rows[0].NameID != firstNameID {
		t.Errorf("persisted saml_session = %+v, want SessionID=sess-abc SpID=7 NameID=%q", rows[0], firstNameID)
	}
	if !rows[0].NotOnOrAfter.Valid {
		t.Error("saml_session NotOnOrAfter must be Valid")
	}

	// (d) an audit record with FactorSAMLSP was emitted.
	recs := h.auditW.all()
	if len(recs) != 1 {
		t.Fatalf("audit records = %d, want 1", len(recs))
	}
	if recs[0].Factor != audit.FactorSAMLSP || recs[0].Event != audit.EventUse {
		t.Errorf("audit record = factor %q event %q, want %q/%q", recs[0].Factor, recs[0].Event, audit.FactorSAMLSP, audit.EventUse)
	}
	if recs[0].AccountID == nil || *recs[0].AccountID != acct.ID {
		t.Errorf("audit AccountID = %v, want %d", recs[0].AccountID, acct.ID)
	}

	// NameID is STABLE across a second SSO (different request ID, same account+SP).
	sess2 := liveSession(acct)
	req2 := h.request(t, "_sso-happy-2", sess2)
	rec2 := httptest.NewRecorder()
	h.idp.HandleSSO(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second SSO status = %d, want 200; body=%s", rec2.Code, rec2.Body.String())
	}
	_, respXML2 := decodeAutoPost(t, rec2.Body.String())
	assertion2, err := spProvider.ParseXMLResponse(respXML2, []string{"_sso-happy-2"}, *acsParsed)
	if err != nil {
		t.Fatalf("second ParseXMLResponse: %v", err)
	}
	if assertion2.Subject.NameID.Value != firstNameID {
		t.Errorf("NameID not stable: first=%q second=%q", firstNameID, assertion2.Subject.NameID.Value)
	}
}

func TestSSOForceAuthnBouncesToLogin(t *testing.T) {
	// ForceAuthn=true + a valid session but NO &reauth= nonce → 302 to /login
	// with a freshly-minted reauth nonce, and NO assertion issued.
	h := newSSOHarness(t, ssoSP())
	sess := liveSession(testAccount())
	req := h.request(t, "_sso-force", sess, func(o *authnReqOpts) {
		o.forceAuthn = true
		// Carry a RelayState so the inbound query has >1 SP-signed param; the
		// bounce must preserve them byte-for-byte (redirect-binding signature).
		o.hasRelay = true
		o.relayState = "rs-force-123"
	})
	// Capture the EXACT raw SP-signed query the SP put on the wire (the redirect
	// binding signs these raw octets); the bounce must echo them verbatim.
	inboundRaw := req.URL.RawQuery
	rec := httptest.NewRecorder()

	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 login bounce; body=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	wantPrefix := testIdPOrigin + "/login?return_to="
	if !strings.HasPrefix(loc, wantPrefix) {
		t.Fatalf("Location = %q, want prefix %q", loc, wantPrefix)
	}
	rt, err := url.QueryUnescape(strings.TrimPrefix(loc, wantPrefix))
	if err != nil {
		t.Fatalf("unescape return_to: %v", err)
	}
	if !strings.HasPrefix(rt, testSSOURL) {
		t.Errorf("return_to = %q, want it to start with %q", rt, testSSOURL)
	}
	// The SP-signed params (SAMLRequest, RelayState) must survive the bounce
	// BYTE-IDENTICAL — re-encoding them would break the SP's redirect-binding
	// signature on the return trip. The return_to's raw query is the inbound raw
	// query with the reauth nonce appended, so the inbound raw octets must appear
	// verbatim as a prefix of the return_to query.
	_, rtQuery, _ := strings.Cut(rt, "?")
	if !strings.HasPrefix(rtQuery, inboundRaw+"&reauth=") {
		t.Errorf("return_to query = %q, want it to start with the verbatim SP-signed query %q followed by &reauth=", rtQuery, inboundRaw)
	}
	// The return_to must carry a single-use reauth nonce so the return trip can
	// satisfy the demand.
	rtu, err := url.Parse(rt)
	if err != nil {
		t.Fatalf("parse return_to: %v", err)
	}
	if rtu.Query().Get("reauth") == "" {
		t.Errorf("return_to %q missing &reauth= nonce", rt)
	}
	// No assertion was issued (no saml_session row, no auto-POST body).
	if rows := h.q.sessions(); len(rows) != 0 {
		t.Errorf("saml_session rows = %d, want 0 (no assertion issued on bounce)", len(rows))
	}
}

func TestSSOForceAuthnStaleSessionRebounces(t *testing.T) {
	// A session whose authTime PREDATES the demand must NOT satisfy ForceAuthn,
	// even when a (matching) reauth nonce is presented. Expect a re-bounce.
	h := newSSOHarness(t, ssoSP())
	ctx := context.Background()

	// Demand a re-auth NOW (the marker timestamp is "now").
	nonce, err := authn.DemandReauth(ctx, h.idp.kv, "saml:reauth:", testAccount().ID)
	if err != nil {
		t.Fatalf("DemandReauth: %v", err)
	}
	// The session's authTime is BEFORE the demand → stale.
	h.q.authTime = time.Now().Add(-time.Hour)

	sess := liveSession(testAccount())
	req := h.request(t, "_sso-force-stale", sess, func(o *authnReqOpts) {
		o.forceAuthn = true
	})
	// Present the demanded nonce on the URL.
	q := req.URL.Query()
	q.Set("reauth", nonce)
	req.URL.RawQuery = q.Encode()

	rec := httptest.NewRecorder()
	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 re-bounce (stale session); body=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, testIdPOrigin+"/login?return_to=") {
		t.Fatalf("Location = %q, want login re-bounce", loc)
	}
	if rows := h.q.sessions(); len(rows) != 0 {
		t.Errorf("saml_session rows = %d, want 0 (stale session must not issue)", len(rows))
	}
}

func TestSSOForceAuthnFreshSessionIssues(t *testing.T) {
	// ForceAuthn=true + a fresh authTime (AFTER the demand) + a valid nonce →
	// the demand is satisfied and the assertion is issued (auto-POST).
	h := newSSOHarness(t, ssoSP())
	ctx := context.Background()

	nonce, err := authn.DemandReauth(ctx, h.idp.kv, "saml:reauth:", testAccount().ID)
	if err != nil {
		t.Fatalf("DemandReauth: %v", err)
	}
	// authTime post-dates the demand → fresh.
	h.q.authTime = time.Now().Add(time.Second)

	sess := liveSession(testAccount())
	req := h.request(t, "_sso-force-fresh", sess, func(o *authnReqOpts) {
		o.forceAuthn = true
	})
	q := req.URL.Query()
	q.Set("reauth", nonce)
	req.URL.RawQuery = q.Encode()

	rec := httptest.NewRecorder()
	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (assertion issued); body=%s", rec.Code, rec.Body.String())
	}
	action, respXML := decodeAutoPost(t, rec.Body.String())
	if action != testACSURL {
		t.Errorf("form action = %q, want ACS %q", action, testACSURL)
	}
	var resp crewjam.Response
	if err := xml.Unmarshal(respXML, &resp); err != nil {
		t.Fatalf("unmarshal Response: %v", err)
	}
	if resp.Assertion == nil {
		t.Error("fresh-session ForceAuthn must issue an Assertion")
	}
	if rows := h.q.sessions(); len(rows) != 1 {
		t.Errorf("saml_session rows = %d, want 1 (assertion issued)", len(rows))
	}
}

func TestSSOForceAuthnPassiveNoPassive(t *testing.T) {
	// ForceAuthn=true + IsPassive=true → IsPassive wins (OASIS): a terminal
	// NoPassive Response, no assertion. Even with a valid session.
	h := newSSOHarness(t, ssoSP())
	sess := liveSession(testAccount())
	req := h.request(t, "_sso-force-passive", sess, func(o *authnReqOpts) {
		o.forceAuthn = true
		o.isPassive = true
	})
	rec := httptest.NewRecorder()

	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 NoPassive POST; body=%s", rec.Code, rec.Body.String())
	}
	action, respXML := decodeAutoPost(t, rec.Body.String())
	if action != testACSURL {
		t.Errorf("form action = %q, want ACS %q", action, testACSURL)
	}

	// Verify the NoPassive Response is signed and carries the right status.
	doc, err := parseXMLSecure(respXML)
	if err != nil {
		t.Fatalf("parseXMLSecure(respXML): %v", err)
	}
	responseEl := doc.Root()
	if responseEl == nil || responseEl.Tag != "Response" {
		t.Fatalf("root element is not Response: %+v", responseEl)
	}
	if err := verifyElementSignature(responseEl, h.idpCert); err != nil {
		t.Errorf("NoPassive Response signature did not verify: %v", err)
	}

	var resp crewjam.Response
	if err := xml.Unmarshal(respXML, &resp); err != nil {
		t.Fatalf("unmarshal NoPassive Response: %v", err)
	}
	if resp.Assertion != nil {
		t.Error("ForceAuthn+IsPassive NoPassive Response must NOT carry an Assertion")
	}
	if resp.Status.StatusCode.Value != statusResponder {
		t.Errorf("top StatusCode = %q, want %q", resp.Status.StatusCode.Value, statusResponder)
	}
	if resp.Status.StatusCode.StatusCode == nil || resp.Status.StatusCode.StatusCode.Value != statusNoPassive {
		t.Errorf("sub StatusCode = %+v, want %q", resp.Status.StatusCode.StatusCode, statusNoPassive)
	}
	// No assertion was issued.
	if rows := h.q.sessions(); len(rows) != 0 {
		t.Errorf("saml_session rows = %d, want 0 (NoPassive issues no assertion)", len(rows))
	}
}

func TestSSOReplayRejected(t *testing.T) {
	h := newSSOHarness(t, ssoSP())
	acct := testAccount()

	// First issue with a given request ID succeeds.
	req1 := h.request(t, "_sso-replay", liveSession(acct))
	rec1 := httptest.NewRecorder()
	h.idp.HandleSSO(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first SSO status = %d, want 200; body=%s", rec1.Code, rec1.Body.String())
	}

	// Re-presenting the SAME request ID (shared KV) is rejected at consume. A
	// replayed AuthnRequest is a browser-navigated dead-end (the IdP cannot safely
	// produce a SAML response), so it 302-redirects to the SPA /error page.
	req2 := h.request(t, "_sso-replay", liveSession(acct))
	rec2 := httptest.NewRecorder()
	h.idp.HandleSSO(rec2, req2)
	if rec2.Code != http.StatusFound {
		t.Fatalf("replay status = %d, want 302 /error; body=%s", rec2.Code, rec2.Body.String())
	}
	if loc := rec2.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=saml_replayed&ref=") {
		t.Fatalf("replay Location = %q, want /error?error=saml_replayed prefix", loc)
	}
	// And no second saml_session row should have been persisted.
	if rows := h.q.sessions(); len(rows) != 1 {
		t.Errorf("saml_session rows = %d after replay, want 1", len(rows))
	}
}

// ── per-app access gate (RBAC, Task 7) ───────────────────────────────────────

// TestSSOAppAccessDeniedInteractive verifies an authenticated user who is not
// authorized for a restricted SP is 302-redirected to the IdP's OWN /error page
// (reason=app_access_denied + the SP display name), issues no assertion, and the
// denial is audited with EventAccessDenied.
func TestSSOAppAccessDeniedInteractive(t *testing.T) {
	sp := ssoSP()
	sp.DisplayName = "Acme Cloud"
	h := newSSOHarness(t, sp)
	h.q.denied = true

	req := h.request(t, "_sso-denied", liveSession(testAccount()))
	rec := httptest.NewRecorder()
	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error redirect; body=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	wantPrefix := testIdPOrigin + "/error?reason=app_access_denied"
	if !strings.HasPrefix(loc, wantPrefix) {
		t.Fatalf("Location = %q, want prefix %q", loc, wantPrefix)
	}
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if got := deniedApplication(t, h, u); got != "Acme Cloud" {
		t.Fatalf("the denial's return_to names %q, want the SP display name", got)
	}
	// No assertion issued → no saml_session row, no SAMLResponse.
	if rows := h.q.sessions(); len(rows) != 0 {
		t.Errorf("saml_session rows = %d, want 0 (denial issues no assertion)", len(rows))
	}
	if samlResponseRe.MatchString(rec.Body.String()) {
		t.Error("denial must not issue a SAMLResponse")
	}

	// A denial audit record (saml_sp / access_denied / account 42) must be emitted.
	recs := h.auditW.all()
	if len(recs) != 1 {
		t.Fatalf("audit records = %d, want 1", len(recs))
	}
	if recs[0].Factor != audit.FactorSAMLSP || recs[0].Event != audit.EventAccessDenied {
		t.Errorf("audit = factor %q event %q, want %q/%q", recs[0].Factor, recs[0].Event, audit.FactorSAMLSP, audit.EventAccessDenied)
	}
	if recs[0].AccountID == nil || *recs[0].AccountID != testAccount().ID {
		t.Errorf("audit AccountID = %v, want %d", recs[0].AccountID, testAccount().ID)
	}
	if recs[0].Detail["reason"] != "manual_deny" {
		t.Errorf("audit reason = %v, want manual_deny", recs[0].Detail["reason"])
	}
}

// TestSSOAppAccessDeniedPassive verifies a denied user on a passive (IsPassive)
// AuthnRequest receives a terminal Responder/RequestDenied Response auto-POSTed
// to the ACS — never the /error redirect — and no assertion is issued.
func TestSSOAppAccessDeniedPassive(t *testing.T) {
	h := newSSOHarness(t, ssoSP())
	h.q.denied = true

	req := h.request(t, "_sso-denied-passive", liveSession(testAccount()), func(o *authnReqOpts) {
		o.isPassive = true
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 RequestDenied POST; body=%s", rec.Code, rec.Body.String())
	}
	action, respXML := decodeAutoPost(t, rec.Body.String())
	if action != testACSURL {
		t.Errorf("form action = %q, want ACS %q", action, testACSURL)
	}

	// The RequestDenied Response goes through buildStatusResponse→signElement, so
	// it must be signed and carry Responder/RequestDenied with no Assertion.
	doc, err := parseXMLSecure(respXML)
	if err != nil {
		t.Fatalf("parseXMLSecure(respXML): %v", err)
	}
	responseEl := doc.Root()
	if responseEl == nil || responseEl.Tag != "Response" {
		t.Fatalf("root element is not Response: %+v", responseEl)
	}
	if err := verifyElementSignature(responseEl, h.idpCert); err != nil {
		t.Errorf("RequestDenied Response signature did not verify: %v", err)
	}

	var resp crewjam.Response
	if err := xml.Unmarshal(respXML, &resp); err != nil {
		t.Fatalf("unmarshal RequestDenied Response: %v", err)
	}
	if resp.Assertion != nil {
		t.Error("RequestDenied Response must NOT carry an Assertion")
	}
	if resp.Status.StatusCode.Value != statusResponder {
		t.Errorf("top StatusCode = %q, want %q", resp.Status.StatusCode.Value, statusResponder)
	}
	if resp.Status.StatusCode.StatusCode == nil || resp.Status.StatusCode.StatusCode.Value != statusRequestDenied {
		t.Errorf("sub StatusCode = %+v, want %q", resp.Status.StatusCode.StatusCode, statusRequestDenied)
	}
	if resp.InResponseTo != "_sso-denied-passive" {
		t.Errorf("InResponseTo = %q, want _sso-denied-passive", resp.InResponseTo)
	}
	if rows := h.q.sessions(); len(rows) != 0 {
		t.Errorf("saml_session rows = %d, want 0 (RequestDenied issues no assertion)", len(rows))
	}
}

func TestSAMLManualAllowProjectsRuleGroups(t *testing.T) {
	sp := ssoSP()
	sp.AttributeMap = []byte(`[{"name":"groups","name_format":"urn:oasis:names:tc:SAML:2.0:attrname-format:basic","source":"groups","multi":true}]`)
	h := newSSOHarness(t, sp)
	decision := appaccess.Decision{
		Allowed:      true,
		Source:       appaccess.SourceManualAllow,
		ManualGroups: []appaccess.GroupMatch{{ID: 10, Slug: "manual", Exposed: true, Matched: true}},
		MatchingRuleGroups: []appaccess.GroupMatch{
			{ID: 11, Slug: "passkeys", Exposed: true, Matched: true},
		},
	}
	h.idp.access = &fakeSAMLAuthorizer{decision: &decision}

	req := h.request(t, "_sso-groups", liveSession(testAccount()))
	rec := httptest.NewRecorder()
	h.idp.HandleSSO(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	_, responseXML := decodeAutoPost(t, rec.Body.String())
	var response crewjam.Response
	if err := xml.Unmarshal(responseXML, &response); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if response.Assertion == nil {
		t.Fatal("response has no assertion")
	}
	var groups []string
	for _, statement := range response.Assertion.AttributeStatements {
		for _, attribute := range statement.Attributes {
			if attribute.Name != "groups" {
				continue
			}
			for _, value := range attribute.Values {
				groups = append(groups, value.Value)
			}
		}
	}
	if strings.Join(groups, ",") != "manual,passkeys" {
		t.Fatalf("groups = %v, want [manual passkeys]", groups)
	}
}

// TestSSOAppAccessPredicateError verifies the SAML gate fails CLOSED: a predicate
// evaluation error is an internal error. The IdP cannot safely produce a SAML
// response, so it 302-redirects to the SPA /error page (server_error) with no
// assertion issued.
func TestSSOAppAccessPredicateError(t *testing.T) {
	h := newSSOHarness(t, ssoSP())
	h.q.authzErr = errStubPredicate

	req := h.request(t, "_sso-predicate-err", liveSession(testAccount()))
	rec := httptest.NewRecorder()
	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error (fail closed); body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=server_error&ref=") {
		t.Fatalf("Location = %q, want /error?error=server_error prefix", loc)
	}
	if rows := h.q.sessions(); len(rows) != 0 {
		t.Errorf("saml_session rows = %d, want 0 (predicate error issues nothing)", len(rows))
	}
	if samlResponseRe.MatchString(rec.Body.String()) {
		t.Error("predicate error must not issue a SAMLResponse")
	}
}

func TestSSOUnknownSPDirectError(t *testing.T) {
	h := newSSOHarness(t, ssoSP())
	// Re-point the fake's SP to a DIFFERENT entity ID so the issuer lookup misses.
	h.q.sp.EntityID = "https://someone-else.example/metadata"

	req := h.request(t, "_sso-unknownsp", liveSession(testAccount()))
	rec := httptest.NewRecorder()
	h.idp.HandleSSO(rec, req)

	// The unknown SP surfaces during parse (parseAuthnRequest → ErrUnknownSP), on
	// the untrusted side of the open-redirect guard. ssoParseError maps the whole
	// parse/validation class to saml_request_invalid and dead-ends at the SPA
	// /error page — it MUST NOT redirect to any SP-supplied URL.
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error; body=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/error?error=saml_request_invalid&ref=") {
		t.Fatalf("Location = %q, want /error?error=saml_request_invalid prefix", loc)
	}
	// Must dead-end at our OWN /error page, never an SP ACS.
	if strings.Contains(loc, "sp.example.test") || strings.Contains(loc, "someone-else.example") {
		t.Errorf("unknown-SP error must NOT redirect to any SP; got Location=%q", loc)
	}
}

func TestSSONameIDPolicyUnproducibleFormatInvalidNameIDPolicy(t *testing.T) {
	// An SP requesting a concrete NameIDPolicy/@Format this IdP does NOT produce
	// for it (the SP is configured persistent-1.1, but it asks for emailAddress)
	// → a terminal Requester/InvalidNameIDPolicy Response with NO Assertion (D8).
	h := newSSOHarness(t, ssoSP())
	sess := liveSession(testAccount())
	req := h.request(t, "_sso-nameidpolicy-bad", sess, func(o *authnReqOpts) {
		o.nameIDFormat = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"
	})
	rec := httptest.NewRecorder()

	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 InvalidNameIDPolicy POST; body=%s", rec.Code, rec.Body.String())
	}
	action, respXML := decodeAutoPost(t, rec.Body.String())
	if action != testACSURL {
		t.Errorf("form action = %q, want ACS %q", action, testACSURL)
	}

	// The InvalidNameIDPolicy Response goes through the same
	// buildStatusResponse→signElement path as NoPassive, so it MUST be signed.
	doc, err := parseXMLSecure(respXML)
	if err != nil {
		t.Fatalf("parseXMLSecure(respXML): %v", err)
	}
	responseEl := doc.Root()
	if responseEl == nil || responseEl.Tag != "Response" {
		t.Fatalf("root element is not Response: %+v", responseEl)
	}
	if err := verifyElementSignature(responseEl, h.idpCert); err != nil {
		t.Errorf("InvalidNameIDPolicy Response signature did not verify: %v", err)
	}

	var resp crewjam.Response
	if err := xml.Unmarshal(respXML, &resp); err != nil {
		t.Fatalf("unmarshal Response: %v", err)
	}
	if resp.Assertion != nil {
		t.Error("InvalidNameIDPolicy Response must NOT carry an Assertion")
	}
	if resp.Status.StatusCode.Value != statusRequester {
		t.Errorf("top StatusCode = %q, want %q", resp.Status.StatusCode.Value, statusRequester)
	}
	if resp.Status.StatusCode.StatusCode == nil || resp.Status.StatusCode.StatusCode.Value != statusInvalidNameIDPolicy {
		t.Errorf("sub StatusCode = %+v, want %q", resp.Status.StatusCode.StatusCode, statusInvalidNameIDPolicy)
	}
	if resp.InResponseTo != "_sso-nameidpolicy-bad" {
		t.Errorf("InResponseTo = %q, want _sso-nameidpolicy-bad", resp.InResponseTo)
	}
	// No assertion issued → no saml_session row.
	if rows := h.q.sessions(); len(rows) != 0 {
		t.Errorf("saml_session rows = %d, want 0 (InvalidNameIDPolicy issues no assertion)", len(rows))
	}
}

func TestSSONameIDPolicyMatchingFormatIssues(t *testing.T) {
	// NameIDPolicy/@Format equal to the SP's configured format → normal assertion.
	h := newSSOHarness(t, ssoSP())
	sess := liveSession(testAccount())
	req := h.request(t, "_sso-nameidpolicy-match", sess, func(o *authnReqOpts) {
		o.nameIDFormat = "urn:oasis:names:tc:SAML:1.1:nameid-format:persistent" // == ssoSP().NameIDFormat
	})
	rec := httptest.NewRecorder()

	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (assertion issued); body=%s", rec.Code, rec.Body.String())
	}
	_, respXML := decodeAutoPost(t, rec.Body.String())
	var resp crewjam.Response
	if err := xml.Unmarshal(respXML, &resp); err != nil {
		t.Fatalf("unmarshal Response: %v", err)
	}
	if resp.Assertion == nil {
		t.Error("matching NameIDPolicy/@Format must issue an Assertion")
	}
	if rows := h.q.sessions(); len(rows) != 1 {
		t.Errorf("saml_session rows = %d, want 1 (assertion issued)", len(rows))
	}
}

func TestSSONameIDPolicyUnspecifiedIssues(t *testing.T) {
	// Format=unspecified is the SP's escape hatch ("IdP, you pick") → normal
	// assertion using the SP's configured format.
	h := newSSOHarness(t, ssoSP())
	sess := liveSession(testAccount())
	req := h.request(t, "_sso-nameidpolicy-unspec", sess, func(o *authnReqOpts) {
		o.nameIDFormat = "urn:oasis:names:tc:SAML:2.0:nameid-format:unspecified"
	})
	rec := httptest.NewRecorder()

	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (assertion issued); body=%s", rec.Code, rec.Body.String())
	}
	_, respXML := decodeAutoPost(t, rec.Body.String())
	var resp crewjam.Response
	if err := xml.Unmarshal(respXML, &resp); err != nil {
		t.Fatalf("unmarshal Response: %v", err)
	}
	if resp.Assertion == nil {
		t.Error("Format=unspecified must issue an Assertion")
	}
	if rows := h.q.sessions(); len(rows) != 1 {
		t.Errorf("saml_session rows = %d, want 1 (assertion issued)", len(rows))
	}
}

// TestSSOPostUnsignedRejected drives HandleSSO with a POST-binding UNSIGNED
// AuthnRequest for an SP that requires signed requests. The enveloped-signature
// gate surfaces errNoSignature, which ssoParseError must map to the client-class
// saml_request_invalid /error redirect (NOT the server_error branch), and no
// SAMLResponse/assertion may be issued. This exercises the full
// handler→ssoParseError mapping, regression-guarding the bug where the
// POST-reachable signature/XML sentinels fell through to the internal branch.
func TestSSOPostUnsignedRejected(t *testing.T) {
	h := newSSOHarness(t, ssoSP()) // ssoSP() has RequireSignedAuthnRequest=true
	// Build an UNSIGNED POST AuthnRequest (sign:false → signCertDER unused).
	req := buildAuthnPost(t, authnReqOpts{
		id:          "_sso-post-unsigned",
		destination: testSSOURL,
		acsURL:      testACSURL,
		sign:        false,
	}, nil)
	req.RemoteAddr = "203.0.113.7:54321"
	req.Header.Set("User-Agent", "test-agent/1.0")
	// Attach a live session: the signature gate must reject BEFORE any
	// session-driven assertion issuance, so this never reaches an auto-POST.
	req = req.WithContext(authn.WithSession(req.Context(), liveSession(testAccount())))
	rec := httptest.NewRecorder()

	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error (unsigned POST rejected at signature gate); body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=saml_request_invalid&ref=") {
		t.Fatalf("Location = %q, want /error?error=saml_request_invalid prefix", loc)
	}
	if body := rec.Body.String(); samlResponseRe.MatchString(body) {
		t.Errorf("rejected request must not issue a SAMLResponse; body=%s", body)
	}
	if rows := h.q.sessions(); len(rows) != 0 {
		t.Errorf("saml_session rows = %d, want 0 (no assertion issued)", len(rows))
	}
}

// TestSSOPostDoctypeRejected drives HandleSSO with a POST-binding body whose XML
// carries a DOCTYPE. parseXMLSecure (run during decode, before the signature
// gate) surfaces errXMLDTD, which ssoParseError must map to the client-class
// saml_request_invalid /error redirect rather than the server_error branch.
// Guards the XXE/DTD-rejection sentinel on the POST intake path.
func TestSSOPostDoctypeRejected(t *testing.T) {
	h := newSSOHarness(t, ssoSP())
	doctypeXML := `<?xml version="1.0"?><!DOCTYPE AuthnRequest [<!ENTITY x "y">]>` +
		`<AuthnRequest xmlns="urn:oasis:names:tc:SAML:2.0:protocol" ID="_sso-post-dtd" Version="2.0">` +
		`<Issuer xmlns="urn:oasis:names:tc:SAML:2.0:assertion">` + testSPEntityID + `</Issuer></AuthnRequest>`
	form := url.Values{}
	form.Set("SAMLRequest", base64.StdEncoding.EncodeToString([]byte(doctypeXML)))
	req := httptest.NewRequest(http.MethodPost, testSSOURL, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(authn.WithSession(req.Context(), liveSession(testAccount())))
	rec := httptest.NewRecorder()

	h.idp.HandleSSO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error (DOCTYPE body rejected); body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=saml_request_invalid&ref=") {
		t.Fatalf("Location = %q, want /error?error=saml_request_invalid prefix", loc)
	}
	if body := rec.Body.String(); samlResponseRe.MatchString(body) {
		t.Errorf("rejected request must not issue a SAMLResponse; body=%s", body)
	}
}

// TestSSOReplayAuditRecord verifies that a replayed AuthnRequest (second
// presentation of the same request ID) emits a saml_sp|fail audit record with
// reason=replayed_request and the SP entity ID, in addition to redirecting to
// the /error page. The session account ID is included because the replay check
// runs AFTER the authenticated session gate.
func TestSSOReplayAuditRecord(t *testing.T) {
	h := newSSOHarness(t, ssoSP())
	acct := testAccount()

	// First issue — consumes the replay key.
	req1 := h.request(t, "_sso-replay-audit", liveSession(acct))
	h.idp.HandleSSO(httptest.NewRecorder(), req1)

	// Clear the audit log so we only see what the replay trip emits.
	h.auditW.mu.Lock()
	h.auditW.records = nil
	h.auditW.mu.Unlock()

	// Re-present the same request ID with a fresh (authenticated) session.
	req2 := h.request(t, "_sso-replay-audit", liveSession(acct))
	rec2 := httptest.NewRecorder()
	h.idp.HandleSSO(rec2, req2)

	if rec2.Code != http.StatusFound {
		t.Fatalf("replay status = %d, want 302 /error; body=%s", rec2.Code, rec2.Body.String())
	}
	if loc := rec2.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=saml_replayed&ref=") {
		t.Fatalf("replay Location = %q, want /error?error=saml_replayed prefix", loc)
	}

	// A saml_sp|fail audit record must be emitted for the replay.
	recs := h.auditW.all()
	if len(recs) != 1 {
		t.Fatalf("audit records = %d on replay, want 1", len(recs))
	}
	rec := recs[0]
	if rec.Factor != audit.FactorSAMLSP || rec.Event != audit.EventFail {
		t.Errorf("audit factor/event = %q/%q, want %q/%q", rec.Factor, rec.Event, audit.FactorSAMLSP, audit.EventFail)
	}
	if rec.AccountID == nil || *rec.AccountID != acct.ID {
		t.Errorf("audit AccountID = %v, want %d", rec.AccountID, acct.ID)
	}
	if got := rec.Detail["reason"]; got != "replayed_request" {
		t.Errorf("audit detail reason = %v, want replayed_request", got)
	}
	if got := rec.Detail["sp"]; got != testSPEntityID {
		t.Errorf("audit detail sp = %v, want %q", got, testSPEntityID)
	}
}

// deniedApplication is the application the error page names for a denial
// link: the label the login context resolves from its return_to. The link
// itself must carry no name.
func deniedApplication(t *testing.T, h *ssoHarness, link *url.URL) string {
	t.Helper()
	if link.Query().Has("app") {
		t.Fatalf("denial link carries an application name: %q", link)
	}
	returnTo := link.Query().Get("return_to")
	if returnTo == "" {
		t.Fatalf("denial link has no return_to: %q", link)
	}
	app, ok, err := h.idp.LoginContext(context.Background(), mustParse(t, testIdPOrigin+returnTo))
	if err != nil || !ok {
		t.Fatalf("return_to %q does not resolve: ok=%v err=%v", returnTo, ok, err)
	}
	return app.Label
}

// A POST-binding request is kept, so its denial names the application and
// can be run again from the kept form.
func TestSSOAppAccessDeniedPostBindingKeepsRequest(t *testing.T) {
	sp := ssoSP()
	sp.DisplayName = "Acme Cloud"
	h := newSSOHarness(t, sp)
	h.q.denied = true
	req := h.signedPost(t, "_sso-denied-post", liveSession(testAccount()))
	rec := httptest.NewRecorder()
	h.idp.HandleSSO(rec, req)
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != http.StatusFound {
		t.Fatalf("status %d Location %q", rec.Code, rec.Header().Get("Location"))
	}
	if !strings.HasPrefix(u.Query().Get("return_to"), "/saml/sso?post=") {
		t.Fatalf("return_to = %q, want the kept form's address", u.Query().Get("return_to"))
	}
	if got := deniedApplication(t, h, u); got != "Acme Cloud" {
		t.Fatalf("denial names %q, want Acme Cloud", got)
	}
}
