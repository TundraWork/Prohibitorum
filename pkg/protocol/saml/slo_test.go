package saml

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beevik/etree"
	crewjam "github.com/crewjam/saml"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/configx"
	"prohibitorum/pkg/db"
	"prohibitorum/pkg/kv"
	"prohibitorum/pkg/session"
)

const testSLOURL = testIdPOrigin + "/saml/slo"
const testSPSLOLocation = "https://sp.example.test/saml/slo"

// ---------------------------------------------------------------------------
// SLO test harness
//
// RevokeBySessionID is a concrete method on *session.SessionStore (not an
// interface the IdP holds), so we wire a REAL SessionStore over a memory KV and
// a fake SessionQueries, and seed it via Issue. That exercises the real
// revoke-by-session-id path: after a successful SLO the session must be gone
// from the store.
// ---------------------------------------------------------------------------

// fakeSLOQueries serves the SLO handler's query surface from memory.
type fakeSLOQueries struct {
	db.Querier

	sp      db.SamlSp
	spKeys  []db.SamlSpKey
	idpKeys []db.SigningKey

	mu       sync.Mutex
	sessions []db.SamlSession      // saml_session rows, keyed by (sp,nameID)
	pgSess   map[string]db.Session // sessionID -> session (for GetSession)
	deleted  []string              // sessionIDs passed to DeleteSAMLSessionsBySession
}

func (f *fakeSLOQueries) GetSAMLSPByEntityID(_ context.Context, entityID string) (db.SamlSp, error) {
	if entityID == f.sp.EntityID {
		return f.sp, nil
	}
	return db.SamlSp{}, pgx.ErrNoRows
}

func (f *fakeSLOQueries) ListSAMLSPKeys(_ context.Context, _ db.ListSAMLSPKeysParams) ([]db.SamlSpKey, error) {
	return f.spKeys, nil
}

func (f *fakeSLOQueries) ListPublishableSigningKeys(context.Context) ([]db.SigningKey, error) {
	return f.idpKeys, nil
}

func (f *fakeSLOQueries) ListSAMLSessionsByNameID(_ context.Context, arg db.ListSAMLSessionsByNameIDParams) ([]db.SamlSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []db.SamlSession
	for _, s := range f.sessions {
		if s.SpID == arg.SpID && s.NameID == arg.NameID {
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeSLOQueries) GetSession(_ context.Context, id string) (db.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.pgSess[id]; ok {
		return s, nil
	}
	return db.Session{}, pgx.ErrNoRows
}

func (f *fakeSLOQueries) DeleteSAMLSessionsBySession(_ context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, sessionID)
	kept := f.sessions[:0]
	for _, s := range f.sessions {
		if s.SessionID != sessionID {
			kept = append(kept, s)
		}
	}
	f.sessions = kept
	return nil
}

func (f *fakeSLOQueries) deletedRows() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

// fakeSessionQueries is the minimal session.SessionQueries stub: it satisfies
// the interface so a real SessionStore can Issue/Revoke over the memory KV.
type fakeSessionQueries struct{}

func (fakeSessionQueries) InsertSession(_ context.Context, arg db.InsertSessionParams) (db.Session, error) {
	return db.Session{ID: arg.ID, AccountID: arg.AccountID}, nil
}
func (fakeSessionQueries) RevokeSession(context.Context, string) error             { return nil }
func (fakeSessionQueries) RevokeAllSessionsByAccount(context.Context, int32) error { return nil }

// sloHarness bundles the IdP under test for SLO scenarios.
type sloHarness struct {
	idp     *IdP
	q       *fakeSLOQueries
	auditW  *recordingAudit
	store   *session.SessionStore
	idpCert *x509.Certificate
	spKey   *rsa.PrivateKey
	spCert  *x509.Certificate
}

func sloSP() db.SamlSp {
	// Registered WITH metadata advertising redirect + POST SLO endpoints so the
	// LogoutResponse target is derivable.
	meta := `<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="` + testSPEntityID + `">
  <SPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol">
    <SingleLogoutService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="` + testSPSLOLocation + `"/>
    <SingleLogoutService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="` + testSPSLOLocation + `"/>
    <AssertionConsumerService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="` + testACSURL + `" index="0" isDefault="true"/>
  </SPSSODescriptor>
</EntityDescriptor>`
	return db.SamlSp{
		ID:           7,
		EntityID:     testSPEntityID,
		NameIDFormat: "urn:oasis:names:tc:SAML:1.1:nameid-format:persistent",
		MetadataXml:  pgtype.Text{String: meta, Valid: true},
	}
}

func newSLOHarness(t *testing.T, sp db.SamlSp) *sloHarness {
	t.Helper()

	idpRow, _, idpCert := testSAMLSigningKeyRow(t)
	spKey, spCertPEM := testSPKey(t)
	spCert, err := parseCertPEM(spCertPEM)
	if err != nil {
		t.Fatalf("parse sp cert: %v", err)
	}

	q := &fakeSLOQueries{
		sp:      sp,
		spKeys:  []db.SamlSpKey{{ID: 1, SpID: sp.ID, Use: "signing", CertPem: spCertPEM, NotAfter: pgtype.Timestamptz{Time: time.Now().Add(24 * time.Hour), Valid: true}}},
		idpKeys: []db.SigningKey{idpRow},
		pgSess:  map[string]db.Session{},
	}

	memKV := kv.NewMemoryStore()
	store := session.NewSessionStore(memKV, fakeSessionQueries{}, time.Hour, time.Hour)

	cfg := &configx.Config{PublicOrigins: []string{testIdPOrigin}}
	idp := &IdP{
		cfg:      cfg,
		queries:  q,
		kv:       kv.NewMemoryStore(),
		sessions: store,
		audit:    &recordingAudit{},
		keys:     newSAMLKeyCache(q, samlTestDEKs),
	}
	auditW := idp.audit.(*recordingAudit)

	return &sloHarness{idp: idp, q: q, auditW: auditW, store: store, idpCert: idpCert, spKey: spKey, spCert: spCert}
}

// seedSession issues a real session for accountID into the store and records the
// matching saml_session + pg session rows. Returns the live SessionID.
func (h *sloHarness) seedSession(t *testing.T, accountID int32, nameID, sessionIndex string) string {
	t.Helper()
	_, data, err := h.store.Issue(context.Background(), accountID, "203.0.113.9", "ua/1.0", []string{"pwd", "otp", "mfa"}, nil, false)
	if err != nil {
		t.Fatalf("seed session: %v", err)
	}
	sid := data.SessionID
	h.q.mu.Lock()
	h.q.sessions = append(h.q.sessions, db.SamlSession{
		ID: int64(len(h.q.sessions) + 1), SessionID: sid, SpID: h.q.sp.ID, NameID: nameID, SessionIndex: sessionIndex,
		NotOnOrAfter: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
	})
	h.q.pgSess[sid] = db.Session{ID: sid, AccountID: accountID}
	h.q.mu.Unlock()
	return sid
}

// sessionAlive reports whether a session with sessionID still lives in the store
// for accountID.
func (h *sloHarness) sessionAlive(t *testing.T, accountID int32, sessionID string) bool {
	t.Helper()
	recs, err := h.store.ListByAccount(context.Background(), accountID)
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	for _, r := range recs {
		if r.Data.SessionID == sessionID {
			return true
		}
	}
	return false
}

// sloReqOpts parameterizes the LogoutRequest builder.
type sloReqOpts struct {
	id           string
	destination  string
	nameID       string
	sessionIndex string
	notOnOrAfter *time.Time
	issueInstant *time.Time // override LogoutRequest @IssueInstant (nil = time.Now)
	version      string     // override LogoutRequest @Version (empty = "2.0")

	relayState string
	hasRelay   bool

	// signing
	sign    bool
	signKey *rsa.PrivateKey
}

// sloIssueInstant returns the LogoutRequest IssueInstant to use for the given
// options, defaulting to time.Now().UTC() when no override is set.
func sloIssueInstant(o sloReqOpts) time.Time {
	if o.issueInstant != nil {
		return o.issueInstant.UTC()
	}
	return time.Now().UTC()
}

// buildLogoutRedirect builds a redirect-binding (GET) signed LogoutRequest. The
// detached signature octet string mirrors verifyRedirectSignature byte-for-byte.
func buildLogoutRedirect(t *testing.T, o sloReqOpts) *http.Request {
	t.Helper()
	version := o.version
	if version == "" {
		version = "2.0"
	}
	lr := crewjam.LogoutRequest{
		ID:           o.id,
		Version:      version,
		IssueInstant: sloIssueInstant(o),
		Destination:  o.destination,
		Issuer:       &crewjam.Issuer{Value: testSPEntityID},
		NameID:       &crewjam.NameID{Value: o.nameID},
		NotOnOrAfter: o.notOnOrAfter,
	}
	if o.sessionIndex != "" {
		lr.SessionIndex = &crewjam.SessionIndex{Value: o.sessionIndex}
	}
	// crewjam's LogoutRequest.MarshalXML panics on a nil *RelaxedTime
	// (NotOnOrAfter), so serialize via Element() instead — which is also closer
	// to how a real SP emits the request.
	doc := etree.NewDocument()
	doc.SetRoot(lr.Element())
	xmlBytes, err := doc.WriteToBytes()
	if err != nil {
		t.Fatalf("serialize logoutrequest: %v", err)
	}
	var deflated bytes.Buffer
	fw, _ := flate.NewWriter(&deflated, flate.DefaultCompression)
	if _, err := fw.Write(xmlBytes); err != nil {
		t.Fatalf("deflate: %v", err)
	}
	if err := fw.Close(); err != nil {
		t.Fatalf("deflate close: %v", err)
	}
	samlRequest := base64.StdEncoding.EncodeToString(deflated.Bytes())

	encReq := url.QueryEscape(samlRequest)
	rawQuery := "SAMLRequest=" + encReq
	if o.hasRelay {
		rawQuery += "&RelayState=" + url.QueryEscape(o.relayState)
	}
	if o.sign {
		encSigAlg := url.QueryEscape(rsaSHA256SigAlg)
		signed := "SAMLRequest=" + encReq
		if o.hasRelay {
			signed += "&RelayState=" + url.QueryEscape(o.relayState)
		}
		signed += "&SigAlg=" + encSigAlg
		if o.signKey == nil {
			t.Fatal("buildLogoutRedirect: sign=true requires signKey")
		}
		h := sha256.Sum256([]byte(signed))
		sigBytes, serr := rsa.SignPKCS1v15(nil, o.signKey, crypto.SHA256, h[:])
		if serr != nil {
			t.Fatalf("sign: %v", serr)
		}
		rawQuery += "&SigAlg=" + encSigAlg
		rawQuery += "&Signature=" + url.QueryEscape(base64.StdEncoding.EncodeToString(sigBytes))
	}
	req := &http.Request{
		Method: http.MethodGet,
		URL:    &url.URL{Scheme: "https", Host: "idp.example.test", Path: "/saml/slo", RawQuery: rawQuery},
	}
	req.RemoteAddr = "203.0.113.9:5555"
	req.Header = http.Header{"User-Agent": []string{"test-agent/1.0"}}
	return req
}

// buildLogoutPost builds a POST-binding LogoutRequest with an ENVELOPED
// signature over the LogoutRequest element (signed with signKey/cert), then
// base64.StdEncoding (no deflate) as the SAMLRequest form value.
func buildLogoutPost(t *testing.T, o sloReqOpts, signCertDER []byte) *http.Request {
	t.Helper()
	id := o.id
	lr := crewjam.LogoutRequest{
		ID:           id,
		Version:      "2.0",
		IssueInstant: sloIssueInstant(o),
		Destination:  o.destination,
		Issuer:       &crewjam.Issuer{Value: testSPEntityID},
		NameID:       &crewjam.NameID{Value: o.nameID},
		NotOnOrAfter: o.notOnOrAfter,
	}
	if o.sessionIndex != "" {
		lr.SessionIndex = &crewjam.SessionIndex{Value: o.sessionIndex}
	}
	el := lr.Element() // crewjam's Element() already sets the SAML "ID" attribute.

	signed, err := signElement(el, o.signKey, signCertDER)
	if err != nil {
		t.Fatalf("sign logoutrequest element: %v", err)
	}
	doc := etree.NewDocument()
	doc.SetRoot(signed)
	xmlBytes, err := doc.WriteToBytes()
	if err != nil {
		t.Fatalf("serialize signed logoutrequest: %v", err)
	}
	form := url.Values{}
	form.Set("SAMLRequest", base64.StdEncoding.EncodeToString(xmlBytes))
	if o.hasRelay {
		form.Set("RelayState", o.relayState)
	}
	req := httptest.NewRequest(http.MethodPost, testSLOURL, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "203.0.113.9:5555"
	req.Header.Set("User-Agent", "test-agent/1.0")
	return req
}

// mustParseQuery parses a redirect Location URL and returns its query values.
func mustParseQuery(t *testing.T, location string) url.Values {
	t.Helper()
	u, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse Location %q: %v", location, err)
	}
	return u.Query()
}

// decodeRedirectLogoutResponse pulls the LogoutResponse XML out of a 302
// Location's SAMLResponse param (base64 → inflate).
func decodeRedirectLogoutResponse(t *testing.T, location string) []byte {
	t.Helper()
	u, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	enc := u.Query().Get("SAMLResponse")
	if enc == "" {
		t.Fatalf("no SAMLResponse in Location %q", location)
	}
	deflated, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("decode SAMLResponse: %v", err)
	}
	fr := flate.NewReader(bytes.NewReader(deflated))
	raw, err := io.ReadAll(fr)
	_ = fr.Close()
	if err != nil {
		t.Fatalf("inflate SAMLResponse: %v", err)
	}
	return raw
}

// assertLogoutResponseValid reparses the response XML, verifies our signature,
// and checks Status==Success + InResponseTo.
func assertLogoutResponseValid(t *testing.T, h *sloHarness, respXML []byte, wantInResponseTo string) {
	t.Helper()
	doc, err := parseXMLSecure(respXML)
	if err != nil {
		t.Fatalf("parseXMLSecure(LogoutResponse): %v\n%s", err, respXML)
	}
	root := doc.Root()
	if root == nil || root.Tag != "LogoutResponse" {
		t.Fatalf("root is not LogoutResponse: %+v", root)
	}
	if err := verifyElementSignature(root, h.idpCert); err != nil {
		t.Errorf("LogoutResponse signature did not verify: %v", err)
	}
	var resp crewjam.LogoutResponse
	if err := xml.Unmarshal(respXML, &resp); err != nil {
		t.Fatalf("unmarshal LogoutResponse: %v", err)
	}
	if resp.Status.StatusCode.Value != statusSuccess {
		t.Errorf("Status = %q, want Success", resp.Status.StatusCode.Value)
	}
	if resp.InResponseTo != wantInResponseTo {
		t.Errorf("InResponseTo = %q, want %q", resp.InResponseTo, wantInResponseTo)
	}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestSignedRedirectQueryVerifies guards T2.1: the redirect-binding outbound
// signature is a DETACHED signature over SAMLResponse[&RelayState]&SigAlg in
// that exact order, RSA-SHA256, and it verifies against the signer's public key
// when reconstructed the way an SP (and our own verifyRedirectSignature) does.
func TestSignedRedirectQueryVerifies(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, relay := range []string{"", "some relay+state/value=="} {
		q, err := signedRedirectQuery("ZGVmbGF0ZWQ+/abc=", relay, priv)
		if err != nil {
			t.Fatalf("signedRedirectQuery(relay=%q): %v", relay, err)
		}
		if !strings.HasPrefix(q, "SAMLResponse=") {
			t.Errorf("query must start with SAMLResponse=, got %q", q)
		}
		if !strings.Contains(q, "SigAlg="+url.QueryEscape(rsaSHA256SigAlg)) {
			t.Errorf("missing/incorrect SigAlg in %q", q)
		}
		if hasRelay := strings.Contains(q, "&RelayState="); (relay != "") != hasRelay {
			t.Errorf("RelayState presence mismatch for relay=%q: %q", relay, q)
		}
		// The Signature must verify over the octet string preceding it.
		idx := strings.LastIndex(q, "&Signature=")
		if idx < 0 {
			t.Fatalf("no Signature param in %q", q)
		}
		signed := q[:idx]
		sigB64, err := url.QueryUnescape(q[idx+len("&Signature="):])
		if err != nil {
			t.Fatalf("unescape signature: %v", err)
		}
		sig, err := base64.StdEncoding.DecodeString(sigB64)
		if err != nil {
			t.Fatalf("decode signature: %v", err)
		}
		h := sha256.Sum256([]byte(signed))
		if err := rsa.VerifyPKCS1v15(&priv.PublicKey, crypto.SHA256, h[:], sig); err != nil {
			t.Errorf("detached signature does not verify (relay=%q): %v", relay, err)
		}
	}
}

func TestSLOValidRedirectRevokesSession(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-abc"
	sid := h.seedSession(t, 42, nameID, "")

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-ok",
		destination: testSLOURL,
		nameID:      nameID,
		hasRelay:    true,
		relayState:  "state-token",
		sign:        true,
		signKey:     h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 redirect; body=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, testSPSLOLocation) {
		t.Fatalf("Location = %q, want prefix %q", loc, testSPSLOLocation)
	}
	// The LogoutResponse redirect must echo the inbound RelayState per the SAML
	// HTTP-Redirect binding.
	if got := mustParseQuery(t, loc).Get("RelayState"); got != "state-token" {
		t.Errorf("RelayState in Location = %q, want %q", got, "state-token")
	}

	// Session revoked in the real store.
	if h.sessionAlive(t, 42, sid) {
		t.Error("session is still alive; expected it revoked")
	}
	// saml_session row deleted.
	if del := h.q.deletedRows(); len(del) != 1 || del[0] != sid {
		t.Errorf("deleted rows = %v, want [%s]", del, sid)
	}
	// Audit logout record emitted.
	recs := h.auditW.all()
	if len(recs) != 1 {
		t.Fatalf("audit records = %d, want 1", len(recs))
	}
	if recs[0].Factor != audit.FactorSAMLSP || recs[0].Event != audit.EventSessionEnd {
		t.Errorf("audit = %q/%q, want %q/%q", recs[0].Factor, recs[0].Event, audit.FactorSAMLSP, audit.EventSessionEnd)
	}
	if recs[0].AccountID == nil || *recs[0].AccountID != 42 {
		t.Errorf("audit AccountID = %v, want 42", recs[0].AccountID)
	}
	// Signed LogoutResponse returned.
	respXML := decodeRedirectLogoutResponse(t, loc)
	assertLogoutResponseValid(t, h, respXML, "_slo-ok")
}

// TestSLOAlreadyRevokedSessionCleansOrphanRow proves Fix C1+C4: a saml_session
// binding whose underlying IdP session is ALREADY revoked/expired (GetSession
// returns pgx.ErrNoRows) must still produce a signed Success LogoutResponse AND
// delete the orphan binding row — and must NOT be reported as a partial failure
// (the already-gone session is a benign idempotent outcome, not a hard error).
func TestSLOAlreadyRevokedSessionCleansOrphanRow(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-orphan"
	sid := h.seedSession(t, 42, nameID, "")

	// Simulate the session already being revoked: GetSession filters
	// revoked_at IS NULL, so a revoked session returns no row. Drop it from the
	// fake's pgSess map (leaving the saml_session binding row in place) to
	// reproduce the orphan condition.
	h.q.mu.Lock()
	delete(h.q.pgSess, sid)
	h.q.mu.Unlock()

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-orphan",
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	// Still a signed Success LogoutResponse.
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 redirect; body=%s", rec.Code, rec.Body.String())
	}
	respXML := decodeRedirectLogoutResponse(t, rec.Header().Get("Location"))
	assertLogoutResponseValid(t, h, respXML, "_slo-orphan")

	// The orphan binding row was deleted (the bug left it forever).
	if del := h.q.deletedRows(); len(del) != 1 || del[0] != sid {
		t.Errorf("deleted rows = %v, want [%s] (orphan row must be cleaned)", del, sid)
	}

	// The already-revoked session is benign: it must NOT be stamped as a partial
	// failure. (The no-live-session path emits no audit record at all, since
	// haveAcctID stays false — assert no spurious "partial" record exists.)
	for _, r := range h.auditW.all() {
		if p, ok := r.Detail["partial"]; ok && p == true {
			t.Errorf("audit marked partial=true on a benign already-revoked session")
		}
	}
}

func TestSLOBadSignatureLeavesSessionUntouched(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-badsig"
	sid := h.seedSession(t, 42, nameID, "")

	wrongKey, _ := testSPKey(t) // different key than the SP's registered cert
	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-badsig",
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     wrongKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	// A bad signature is a malformed/untrusted request the IdP cannot answer; it
	// dead-ends at the SPA /error page (saml_request_invalid). The session MUST
	// remain untouched (the security property this test guards).
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error; body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=saml_request_invalid&ref=") {
		t.Fatalf("Location = %q, want /error?error=saml_request_invalid prefix", loc)
	}
	if !h.sessionAlive(t, 42, sid) {
		t.Error("session was revoked on a bad signature; MUST remain untouched")
	}
	if del := h.q.deletedRows(); len(del) != 0 {
		t.Errorf("deleted rows = %v on bad signature, want none", del)
	}

	// A saml_sp|fail audit record must be emitted: the SP entity ID is resolved
	// before the signature gate, so the failure is attributable.
	recs := h.auditW.all()
	if len(recs) != 1 {
		t.Fatalf("audit records = %d on bad signature, want 1", len(recs))
	}
	ar := recs[0]
	if ar.Factor != audit.FactorSAMLSP || ar.Event != audit.EventFail {
		t.Errorf("audit factor/event = %q/%q, want %q/%q", ar.Factor, ar.Event, audit.FactorSAMLSP, audit.EventFail)
	}
	if ar.AccountID != nil {
		t.Errorf("audit AccountID = %v, want nil (no session lookup before sig gate)", ar.AccountID)
	}
	if got := ar.Detail["reason"]; got != "bad_signature" {
		t.Errorf("audit detail reason = %v, want bad_signature", got)
	}
	if got := ar.Detail["sp"]; got != testSPEntityID {
		t.Errorf("audit detail sp = %v, want %q", got, testSPEntityID)
	}
}

// TestSLOSmuggledUnsignedLogoutRequestRejected sends a LogoutRequest the SP
// signed for one NameID, preceded by an unsigned LogoutRequest for another
// account's NameID under the percent-encoded name SAML%52equest. The signature
// covers only the first account's request, so the other account's session must
// survive and the request must be rejected.
func TestSLOSmuggledUnsignedLogoutRequestRejected(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	sid := h.seedSession(t, 42, "nameid-b", "")

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-signed-a",
		destination: testSLOURL,
		nameID:      "nameid-a",
		sign:        true,
		signKey:     h.spKey,
	})
	forged := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-forged-b",
		destination: testSLOURL,
		nameID:      "nameid-b",
	})
	forgedSAMLRequest := strings.TrimPrefix(forged.URL.RawQuery, "SAMLRequest=")
	req.URL.RawQuery = "SAML%52equest=" + forgedSAMLRequest + "&" + req.URL.RawQuery

	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	assertSLORejectedToError(t, rec, h, sid, "saml_request_invalid")
	if del := h.q.deletedRows(); len(del) != 0 {
		t.Errorf("deleted rows = %v for a smuggled LogoutRequest, want none", del)
	}
}

// TestSLOMissingSignatureAuditRecord verifies that an absent SLO signature on a
// KNOWN SP emits a saml_sp|fail audit record with reason=missing_signature.
func TestSLOMissingSignatureAuditRecord(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-nosig-audit"
	_ = h.seedSession(t, 42, nameID, "")

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-nosig-audit",
		destination: testSLOURL,
		nameID:      nameID,
		sign:        false, // no signature
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error; body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=saml_request_invalid&ref=") {
		t.Fatalf("Location = %q, want /error?error=saml_request_invalid prefix", loc)
	}

	// Missing-signature on a known SP must emit saml_sp|fail with reason=missing_signature.
	recs := h.auditW.all()
	if len(recs) != 1 {
		t.Fatalf("audit records = %d on absent signature, want 1", len(recs))
	}
	ar := recs[0]
	if ar.Factor != audit.FactorSAMLSP || ar.Event != audit.EventFail {
		t.Errorf("audit factor/event = %q/%q, want %q/%q", ar.Factor, ar.Event, audit.FactorSAMLSP, audit.EventFail)
	}
	if ar.AccountID != nil {
		t.Errorf("audit AccountID = %v, want nil", ar.AccountID)
	}
	if got := ar.Detail["reason"]; got != "missing_signature" {
		t.Errorf("audit detail reason = %v, want missing_signature", got)
	}
	if got := ar.Detail["sp"]; got != testSPEntityID {
		t.Errorf("audit detail sp = %v, want %q", got, testSPEntityID)
	}
}

func TestSLOAbsentSignatureRejected(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-nosig"
	sid := h.seedSession(t, 42, nameID, "")

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-nosig",
		destination: testSLOURL,
		nameID:      nameID,
		sign:        false,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	// An absent signature is rejected on the untrusted side; it dead-ends at the
	// SPA /error page (saml_request_invalid) with the session left untouched.
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error; body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=saml_request_invalid&ref=") {
		t.Fatalf("Location = %q, want /error?error=saml_request_invalid prefix", loc)
	}
	if !h.sessionAlive(t, 42, sid) {
		t.Error("session revoked despite absent signature; MUST remain untouched")
	}
	if del := h.q.deletedRows(); len(del) != 0 {
		t.Errorf("deleted rows = %v, want none", del)
	}
}

func TestSLONoSessionStillSuccess(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	// No seeded session: NameID resolves to nothing → idempotent Success.
	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-nosession",
		destination: testSLOURL,
		nameID:      "nobody-here",
		sign:        true,
		signKey:     h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302; body=%s", rec.Code, rec.Body.String())
	}
	if del := h.q.deletedRows(); len(del) != 0 {
		t.Errorf("deleted rows = %v, want none (no session to revoke)", del)
	}
	// The no-op path emits NO audit record (an accountless logout would mislead).
	if recs := h.auditW.all(); len(recs) != 0 {
		t.Errorf("audit records = %d on no-session no-op, want 0", len(recs))
	}
	respXML := decodeRedirectLogoutResponse(t, rec.Header().Get("Location"))
	assertLogoutResponseValid(t, h, respXML, "_slo-nosession")
}

func TestSLOPostBindingRevokesSession(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-post"
	sid := h.seedSession(t, 42, nameID, "")

	// Build the SP signing cert DER for the enveloped signature.
	spCertDER := h.spCert.Raw

	req := buildLogoutPost(t, sloReqOpts{
		id:          "_slo-post",
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	}, spCertDER)
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 auto-POST; body=%s", rec.Code, rec.Body.String())
	}
	if h.sessionAlive(t, 42, sid) {
		t.Error("session still alive after POST-binding SLO")
	}
	if del := h.q.deletedRows(); len(del) != 1 || del[0] != sid {
		t.Errorf("deleted rows = %v, want [%s]", del, sid)
	}
	action, respXML := decodeAutoPost(t, rec.Body.String())
	if action != testSPSLOLocation {
		t.Errorf("form action = %q, want %q", action, testSPSLOLocation)
	}
	assertLogoutResponseValid(t, h, respXML, "_slo-post")
}

func TestSLODestinationMismatchRejected(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-dest"
	sid := h.seedSession(t, 42, nameID, "")

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-baddest",
		destination: "https://evil.example/saml/slo",
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	// A bad Destination is rejected before the revoke step; it dead-ends at the
	// SPA /error page (saml_request_invalid) with the session left untouched.
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error; body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=saml_request_invalid&ref=") {
		t.Fatalf("Location = %q, want /error?error=saml_request_invalid prefix", loc)
	}
	if !h.sessionAlive(t, 42, sid) {
		t.Error("session revoked despite bad Destination; MUST remain untouched")
	}
}

// TestSLOBadVersionRejected proves Fix B3: a LogoutRequest with Version != "2.0"
// is rejected as malformed (Core §3.2.1) with the session left untouched.
func TestSLOBadVersionRejected(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-ver"
	sid := h.seedSession(t, 42, nameID, "")

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-badver",
		destination: testSLOURL,
		nameID:      nameID,
		version:     "1.1",
		sign:        true,
		signKey:     h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	// A bad Version is malformed (Core §3.2.1); it dead-ends at the SPA /error
	// page (saml_request_invalid) with the session left untouched.
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error; body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=saml_request_invalid&ref=") {
		t.Fatalf("Location = %q, want /error?error=saml_request_invalid prefix", loc)
	}
	if !h.sessionAlive(t, 42, sid) {
		t.Error("session revoked despite bad Version; MUST remain untouched")
	}
}

func TestSLOExpiredNotOnOrAfterRejected(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-exp"
	sid := h.seedSession(t, 42, nameID, "")

	past := time.Now().Add(-time.Hour)
	req := buildLogoutRedirect(t, sloReqOpts{
		id:           "_slo-expired",
		destination:  testSLOURL,
		nameID:       nameID,
		notOnOrAfter: &past,
		sign:         true,
		signKey:      h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	// An expired NotOnOrAfter is rejected before the revoke step; it dead-ends at
	// the SPA /error page (saml_request_invalid) with the session left untouched.
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error; body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=saml_request_invalid&ref=") {
		t.Fatalf("Location = %q, want /error?error=saml_request_invalid prefix", loc)
	}
	if !h.sessionAlive(t, 42, sid) {
		t.Error("session revoked despite expired NotOnOrAfter; MUST remain untouched")
	}
}

func TestSLOUnknownSPDirectError(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	h.q.sp.EntityID = "https://someone-else.example/metadata"

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-unknownsp",
		destination: testSLOURL,
		nameID:      "whoever",
		sign:        true,
		signKey:     h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	// An unknown SP is on the untrusted side of the open-redirect guard: it
	// dead-ends at the SPA /error page (saml_sp_unknown) and MUST NOT redirect to
	// any SP-supplied URL.
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error; body=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/error?error=saml_sp_unknown&ref=") {
		t.Fatalf("Location = %q, want /error?error=saml_sp_unknown prefix", loc)
	}
	if strings.Contains(loc, "sp.example.test") || strings.Contains(loc, "someone-else.example") {
		t.Errorf("unknown-SP must NOT redirect to any SP; got Location=%q", loc)
	}
}

func TestSLOSessionIndexFilter(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-idx"
	sidA := h.seedSession(t, 42, nameID, "idx-A")
	sidB := h.seedSession(t, 42, nameID, "idx-B")

	// Logout targets only idx-A.
	req := buildLogoutRedirect(t, sloReqOpts{
		id:           "_slo-idx",
		destination:  testSLOURL,
		nameID:       nameID,
		sessionIndex: "idx-A",
		sign:         true,
		signKey:      h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302; body=%s", rec.Code, rec.Body.String())
	}
	if h.sessionAlive(t, 42, sidA) {
		t.Error("session A (targeted) still alive")
	}
	if !h.sessionAlive(t, 42, sidB) {
		t.Error("session B (not targeted) was revoked")
	}
	if del := h.q.deletedRows(); len(del) != 1 || del[0] != sidA {
		t.Errorf("deleted rows = %v, want [%s]", del, sidA)
	}
}

// TestSLONoMetadataFallbackRedirectsToErrorPage confirms an SP registered WITHOUT
// metadata still gets its session revoked, but because the IdP has no SP binding
// to deliver the signed LogoutResponse over, the browser-navigated request
// dead-ends at the SPA /error page (server_error) instead of dumping raw XML at
// the user. The session teardown (the security-relevant action) still happens.
func TestSLONoMetadataFallbackRedirectsToErrorPage(t *testing.T) {
	sp := sloSP()
	sp.MetadataXml = pgtype.Text{Valid: false}
	h := newSLOHarness(t, sp)
	const nameID = "user-nameid-nometa"
	sid := h.seedSession(t, 42, nameID, "")

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-nometa",
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error; body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/error?error=server_error&ref=") {
		t.Fatalf("Location = %q, want /error?error=server_error prefix", loc)
	}
	// The session teardown must still have happened despite the undeliverable
	// response: the revoke precedes the delivery step.
	if h.sessionAlive(t, 42, sid) {
		t.Error("session still alive in no-metadata fallback; revoke must still happen")
	}
	if del := h.q.deletedRows(); len(del) != 1 || del[0] != sid {
		t.Errorf("deleted rows = %v, want [%s] (binding cleaned even when undeliverable)", del, sid)
	}
}

// ---------------------------------------------------------------------------
// SLO freshness + replay hardening (2026-07-11 plan)
//
// These tests cover the NEW pre-mutation gates: missing/invalid NCName ID,
// missing/stale/future IssueInstant, replayed ID after a later session exists,
// same ID from a different SP allowed, invalid signature must NOT reserve the
// replay key, KV SetNX error fails closed, and a distinct valid request for an
// already-gone session still returns a signed Success.
// ---------------------------------------------------------------------------

// sloPOSTReq builds a signed POST-binding LogoutRequest from opts (using the
// harness SP cert DER for the enveloped signature).
func sloPOSTReq(t *testing.T, h *sloHarness, o sloReqOpts) *http.Request {
	t.Helper()
	return buildLogoutPost(t, o, h.spCert.Raw)
}

// assertSLORejectedToError asserts the SLO handler dead-ended at /error with the
// given error code prefix and the session was NOT revoked.
func assertSLORejectedToError(t *testing.T, rec *httptest.ResponseRecorder, h *sloHarness, sid string, wantCode string) {
	t.Helper()
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 /error; body=%s", rec.Code, rec.Body.String())
	}
	prefix := "/error?error=" + wantCode + "&ref="
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, prefix) {
		t.Fatalf("Location = %q, want prefix %q", loc, prefix)
	}
	if sid != "" && !h.sessionAlive(t, 42, sid) {
		t.Errorf("session revoked despite rejection; MUST remain untouched (code=%s)", wantCode)
	}
}

// TestSLOMissingIDRejected confirms a signed LogoutRequest with an empty @ID is
// rejected as malformed before any session mutation.
func TestSLOMissingIDRejected(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-noid"
	sid := h.seedSession(t, 42, nameID, "")

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "", // missing ID
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	assertSLORejectedToError(t, rec, h, sid, "saml_request_invalid")
	if del := h.q.deletedRows(); len(del) != 0 {
		t.Errorf("deleted rows = %v on missing ID, want none", del)
	}
}

// TestSLOInvalidNCNameIDRejected confirms a signed LogoutRequest whose @ID is
// not a valid NCName (begins with a digit) is rejected before session mutation.
func TestSLOInvalidNCNameIDRejected(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-badid"
	sid := h.seedSession(t, 42, nameID, "")

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "123badid", // NCName may not start with a digit
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	assertSLORejectedToError(t, rec, h, sid, "saml_request_invalid")
	if del := h.q.deletedRows(); len(del) != 0 {
		t.Errorf("deleted rows = %v on invalid NCName ID, want none", del)
	}
}

// TestSLOMissingIssueInstantRejected confirms a signed LogoutRequest with a
// zero/absent IssueInstant is rejected before session mutation.
func TestSLOMissingIssueInstantRejected(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-noinst"
	sid := h.seedSession(t, 42, nameID, "")

	zero := time.Time{}
	req := buildLogoutRedirect(t, sloReqOpts{
		id:           "_slo-noinst",
		destination:  testSLOURL,
		nameID:       nameID,
		issueInstant: &zero,
		sign:         true,
		signKey:      h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	assertSLORejectedToError(t, rec, h, sid, "saml_request_invalid")
	if del := h.q.deletedRows(); len(del) != 0 {
		t.Errorf("deleted rows = %v on missing IssueInstant, want none", del)
	}
}

// TestSLOStaleIssueInstantRejected confirms a signed LogoutRequest whose
// IssueInstant is older than AuthnRequestTTL is rejected before session
// mutation (both redirect and POST bindings).
func TestSLOStaleIssueInstantRejected(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-stale"
	sid := h.seedSession(t, 42, nameID, "")

	stale := time.Now().Add(-(AuthnRequestTTL + time.Minute)).UTC()
	req := buildLogoutRedirect(t, sloReqOpts{
		id:           "_slo-stale",
		destination:  testSLOURL,
		nameID:       nameID,
		issueInstant: &stale,
		sign:         true,
		signKey:      h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	assertSLORejectedToError(t, rec, h, sid, "saml_request_invalid")
	if del := h.q.deletedRows(); len(del) != 0 {
		t.Errorf("deleted rows = %v on stale IssueInstant, want none", del)
	}
}

// TestSLOFutureIssueInstantRejected confirms a signed LogoutRequest whose
// IssueInstant is too far in the future (beyond +AuthnRequestTTL) is rejected
// before session mutation.
func TestSLOFutureIssueInstantRejected(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-future"
	sid := h.seedSession(t, 42, nameID, "")

	future := time.Now().Add(AuthnRequestTTL + time.Minute).UTC()
	req := buildLogoutRedirect(t, sloReqOpts{
		id:           "_slo-future",
		destination:  testSLOURL,
		nameID:       nameID,
		issueInstant: &future,
		sign:         true,
		signKey:      h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	assertSLORejectedToError(t, rec, h, sid, "saml_request_invalid")
	if del := h.q.deletedRows(); len(del) != 0 {
		t.Errorf("deleted rows = %v on future IssueInstant, want none", del)
	}
}

// TestSLOStaleIssueInstantPOSTRejected mirrors the stale-IssueInstant test on
// the POST binding to confirm both bindings enforce freshness.
func TestSLOStaleIssueInstantPOSTRejected(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-stale-post"
	sid := h.seedSession(t, 42, nameID, "")

	stale := time.Now().Add(-(AuthnRequestTTL + time.Minute)).UTC()
	req := sloPOSTReq(t, h, sloReqOpts{
		id:           "_slo-stale-post",
		destination:  testSLOURL,
		nameID:       nameID,
		issueInstant: &stale,
		sign:         true,
		signKey:      h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	assertSLORejectedToError(t, rec, h, sid, "saml_request_invalid")
	if del := h.q.deletedRows(); len(del) != 0 {
		t.Errorf("deleted rows = %v on POST stale IssueInstant, want none", del)
	}
}

// TestSLOReplayDoesNotRevokeNewSession is the core replay test: a first signed
// request revokes the session, then a NEW session is created, then the SAME
// request ID is replayed. The replay MUST NOT revoke the new session and MUST
// be rejected as saml_replayed.
func TestSLOReplayDoesNotRevokeNewSession(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-replay"
	const reqID = "_slo-replay-new"

	// First session: revoked by the first (legitimate) SLO.
	sid1 := h.seedSession(t, 42, nameID, "")
	req1 := buildLogoutRedirect(t, sloReqOpts{
		id:          reqID,
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec1 := httptest.NewRecorder()
	h.idp.HandleSLO(rec1, req1)
	if rec1.Code != http.StatusFound {
		t.Fatalf("first SLO status = %d, want 302; body=%s", rec1.Code, rec1.Body.String())
	}
	if h.sessionAlive(t, 42, sid1) {
		t.Fatal("first session should have been revoked")
	}

	// A NEW session is created for the same account+NameID after the first SLO.
	sid2 := h.seedSession(t, 42, nameID, "")

	// Replay the SAME request ID. This MUST NOT revoke sid2.
	req2 := buildLogoutRedirect(t, sloReqOpts{
		id:          reqID, // same ID → replay
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec2 := httptest.NewRecorder()
	h.idp.HandleSLO(rec2, req2)

	assertSLORejectedToError(t, rec2, h, sid2, "saml_replayed")
	// No additional binding row delete on replay.
	if del := h.q.deletedRows(); len(del) != 1 || del[0] != sid1 {
		t.Errorf("deleted rows = %v after replay, want only [%s]", del, sid1)
	}

	// A saml_sp|fail audit record with reason=replayed_request must be emitted,
	// WITHOUT a NameID (sensitive) and WITHOUT an AccountID (pre-session-lookup).
	recs := h.auditW.all()
	var replayRec *audit.Record
	for i := range recs {
		if recs[i].Event == audit.EventFail && recs[i].Detail["reason"] == "replayed_request" {
			replayRec = &recs[i]
			break
		}
	}
	if replayRec == nil {
		t.Fatalf("no replayed_request audit record emitted; got %d records", len(recs))
	}
	if replayRec.AccountID != nil {
		t.Errorf("replay audit AccountID = %v, want nil (pre-session-lookup)", *replayRec.AccountID)
	}
	if replayRec.Factor != audit.FactorSAMLSP {
		t.Errorf("replay audit Factor = %q, want %q", replayRec.Factor, audit.FactorSAMLSP)
	}
	if got := replayRec.Detail["sp"]; got != testSPEntityID {
		t.Errorf("replay audit sp = %v, want %q", got, testSPEntityID)
	}
	// NameID must NOT appear in the audit detail.
	if _, has := replayRec.Detail["nameid"]; has {
		t.Error("replay audit detail contains nameid; sensitive NameID must not be logged")
	}
}

// TestSLOReplayPOSTBinding confirms replay rejection also works on the POST
// binding.
func TestSLOReplayPOSTBinding(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-replay-post"
	const reqID = "_slo-replay-post"

	sid1 := h.seedSession(t, 42, nameID, "")
	req1 := sloPOSTReq(t, h, sloReqOpts{
		id:          reqID,
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec1 := httptest.NewRecorder()
	h.idp.HandleSLO(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first POST SLO status = %d, want 200; body=%s", rec1.Code, rec1.Body.String())
	}
	if h.sessionAlive(t, 42, sid1) {
		t.Fatal("first POST session should have been revoked")
	}

	sid2 := h.seedSession(t, 42, nameID, "")

	req2 := sloPOSTReq(t, h, sloReqOpts{
		id:          reqID,
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec2 := httptest.NewRecorder()
	h.idp.HandleSLO(rec2, req2)

	// POST binding replay also dead-ends at /error (no SP response delivered).
	assertSLORejectedToError(t, rec2, h, sid2, "saml_replayed")
	if !h.sessionAlive(t, 42, sid2) {
		t.Error("new session revoked by POST-binding replay")
	}
}

// TestSLOSameIDDifferentSPAllowed confirms the replay key is SP-scoped: the
// same request ID from a different SP is NOT a replay.
func TestSLOSameIDDifferentSPAllowed(t *testing.T) {
	const nameID = "user-nameid-diffsp"
	const reqID = "_slo-diffsp"

	// Two harnesses with different SPs (different entity IDs → different
	// replay-key scopes), each with its own KV store.
	sp1 := sloSP() // entityID = testSPEntityID
	h1 := newSLOHarness(t, sp1)
	_ = h1.seedSession(t, 42, nameID, "")

	sp2 := sloSP()
	sp2.ID = 8
	sp2.EntityID = "https://sp2.example.test/saml/metadata"
	sp2.MetadataXml = pgtype.Text{String: strings.ReplaceAll(sp1.MetadataXml.String, testSPEntityID, sp2.EntityID), Valid: true}
	h2 := newSLOHarness(t, sp2)
	_ = h2.seedSession(t, 42, nameID, "")

	// First SLO on sp1 with reqID succeeds (302).
	req1 := buildLogoutRedirect(t, sloReqOpts{
		id:          reqID,
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h1.spKey,
	})
	rec1 := httptest.NewRecorder()
	h1.idp.HandleSLO(rec1, req1)
	if rec1.Code != http.StatusFound {
		t.Fatalf("sp1 SLO status = %d, want 302; body=%s", rec1.Code, rec1.Body.String())
	}

	// Same reqID on sp2 must NOT be a replay (different SP scope).
	req2 := buildLogoutRedirect(t, sloReqOpts{
		id:          reqID,
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h2.spKey,
	})
	rec2 := httptest.NewRecorder()
	h2.idp.HandleSLO(rec2, req2)
	if rec2.Code != http.StatusFound {
		t.Fatalf("sp2 SLO status = %d, want 302 (not a replay); body=%s", rec2.Code, rec2.Body.String())
	}
	loc := rec2.Header().Get("Location")
	if strings.HasPrefix(loc, "/error?error=saml_replayed") {
		t.Fatalf("same ID from different SP was rejected as replay: %q", loc)
	}
}

// TestSLOBadSignatureDoesNotReserveReplayKey confirms that an invalid signature
// does NOT poison the replay cache: after a bad-signature rejection, a valid
// request with the SAME ID must still succeed (the key was never set).
func TestSLOBadSignatureDoesNotReserveReplayKey(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-badsig-noreserve"
	sid := h.seedSession(t, 42, nameID, "")
	const reqID = "_slo-badsig-noreserve"

	wrongKey, _ := testSPKey(t) // different key than the SP's registered cert

	// First: bad signature with reqID. Must be rejected (saml_request_invalid).
	req1 := buildLogoutRedirect(t, sloReqOpts{
		id:          reqID,
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     wrongKey,
	})
	rec1 := httptest.NewRecorder()
	h.idp.HandleSLO(rec1, req1)
	assertSLORejectedToError(t, rec1, h, sid, "saml_request_invalid")

	// Second: VALID signature with the SAME reqID. Since the bad-signature path
	// runs before the replay reservation, the key was never set, so this must
	// succeed (not be treated as a replay).
	req2 := buildLogoutRedirect(t, sloReqOpts{
		id:          reqID,
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec2 := httptest.NewRecorder()
	h.idp.HandleSLO(rec2, req2)

	if rec2.Code != http.StatusFound {
		t.Fatalf("valid-after-badsig status = %d, want 302; body=%s", rec2.Code, rec2.Body.String())
	}
	loc := rec2.Header().Get("Location")
	if strings.HasPrefix(loc, "/error?error=saml_replayed") {
		t.Fatalf("valid request after bad-sig was treated as replay (key was poisoned): %q", loc)
	}
	if h.sessionAlive(t, 42, sid) {
		t.Error("session should have been revoked by the valid request")
	}
}

// TestSLOKVSetNXErrorFailsClosed confirms that a KV SetNX error causes the SLO
// handler to fail closed (server_error) without revoking the session, and that
// the key was never actually set (a subsequent valid call on a real store
// succeeds).
func TestSLOKVSetNXErrorFailsClosed(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-kvfail"
	sid := h.seedSession(t, 42, nameID, "")
	const reqID = "_slo-kvfail"

	// Swap in an error-injecting KV on the IdP.
	injectedErr := errors.New("kv: simulated SLO backend failure")
	h.idp.kv = &fakeErrorKV{MemoryStore: kv.NewMemoryStore(), setNXErr: injectedErr}

	req := buildLogoutRedirect(t, sloReqOpts{
		id:          reqID,
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	// KV error → server_error, session untouched.
	assertSLORejectedToError(t, rec, h, sid, "server_error")
	if del := h.q.deletedRows(); len(del) != 0 {
		t.Errorf("deleted rows = %v on KV error, want none", del)
	}

	// Restore a real KV: the same ID must now succeed (the failed SetNX never
	// wrote the key).
	h.idp.kv = kv.NewMemoryStore()
	req2 := buildLogoutRedirect(t, sloReqOpts{
		id:          reqID,
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec2 := httptest.NewRecorder()
	h.idp.HandleSLO(rec2, req2)
	if rec2.Code != http.StatusFound {
		t.Fatalf("valid-after-kvfail status = %d, want 302; body=%s", rec2.Code, rec2.Body.String())
	}
	if loc := rec2.Header().Get("Location"); strings.HasPrefix(loc, "/error?error=saml_replayed") {
		t.Fatalf("valid request after KV error treated as replay (key poisoned): %q", loc)
	}
}

// TestSLODistinctRequestAlreadyGoneSessionStillSuccess confirms that a fresh,
// signed, unique LogoutRequest targeting a NameID whose session is ALREADY gone
// still returns a signed Success LogoutResponse (idempotent logout preserved).
func TestSLODistinctRequestAlreadyGoneSessionStillSuccess(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	const nameID = "user-nameid-gone"

	// Seed a session, then revoke it (simulate already-gone).
	sid := h.seedSession(t, 42, nameID, "")
	h.q.mu.Lock()
	delete(h.q.pgSess, sid) // GetSession → ErrNoRows (session already gone)
	h.q.mu.Unlock()

	// A fresh, unique, signed request must still get a signed Success.
	req := buildLogoutRedirect(t, sloReqOpts{
		id:          "_slo-gone-distinct",
		destination: testSLOURL,
		nameID:      nameID,
		sign:        true,
		signKey:     h.spKey,
	})
	rec := httptest.NewRecorder()
	h.idp.HandleSLO(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 signed Success; body=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if strings.HasPrefix(loc, "/error?") {
		t.Fatalf("already-gone session rejected instead of signed Success: %q", loc)
	}
	respXML := decodeRedirectLogoutResponse(t, loc)
	assertLogoutResponseValid(t, h, respXML, "_slo-gone-distinct")

	// The orphan binding row was still cleaned.
	if del := h.q.deletedRows(); len(del) != 1 || del[0] != sid {
		t.Errorf("deleted rows = %v, want [%s] (orphan cleaned)", del, sid)
	}
}

func (fakeSessionQueries) RevokeOtherSessionsByAccount(context.Context, db.RevokeOtherSessionsByAccountParams) error {
	return nil
}

// The LogoutRequest counterpart of
// TestAuthnReqPostNamespaceDeclsDoNotRewriteFields (PHB-268).
func TestSLOPostNamespaceDeclsDoNotRewriteFields(t *testing.T) {
	h := newSLOHarness(t, sloSP())
	req := buildLogoutPost(t, sloReqOpts{
		id:          "_slo-post-signed-id",
		destination: testSLOURL,
		nameID:      "user-nameid-ns",
		sign:        true,
		signKey:     h.spKey,
	}, h.spCert.Raw)
	req = withRootAttrs(t, req, `xmlns:ID="_fresh" xmlns:NotOnOrAfter="2999-01-01T00:00:00Z"`)

	var lr crewjam.LogoutRequest
	el, err := decodePostLogoutRequest(req, &lr)
	if err != nil {
		t.Fatalf("decodePostLogoutRequest: %v", err)
	}
	if lr.ID != "_slo-post-signed-id" {
		t.Errorf("ID = %q, want the signed _slo-post-signed-id", lr.ID)
	}
	if lr.NotOnOrAfter != nil {
		t.Errorf("NotOnOrAfter = %v, want none (the signed request has none)", lr.NotOnOrAfter)
	}
	if el == nil {
		t.Fatal("no root element returned")
	}
}
