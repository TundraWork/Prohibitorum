package server

// Coverage for PHB-322 rule B: skipping the consent screen, and where an
// application that skips it sends identity data, are the admin's decisions;
// any other destination change drops the consents given for the old one.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/db"
)

type destinationFixture struct {
	base    *writeFixFixture
	s       *Server
	suffix  string
	admin   *authn.Session
	manager *authn.Session
	user    int32
}

func newDestinationFixture(t *testing.T) *destinationFixture {
	t.Helper()
	base := newWriteFixFixture(t)
	ctx := context.Background()
	suffix := writeFixSuffix(t)
	account := func(name string) int32 {
		var id int32
		if err := base.pool.QueryRow(ctx, `INSERT INTO account (username, display_name, webauthn_user_handle) VALUES ($1,$1,$2) RETURNING id`,
			name+"_"+suffix, []byte(name+suffix)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = base.pool.Exec(context.Background(), `DELETE FROM account WHERE id = $1`, id) })
		return id
	}
	managerID := account("mgr")
	userID := account("usr")
	// Both sessions are inside their sudo window: the rule is about who may
	// decide, not about how recently they authenticated.
	fresh := &authn.SessionData{SudoUntil: time.Now().Add(time.Hour)}
	return &destinationFixture{
		base:    base,
		s:       base.server.server,
		suffix:  suffix,
		admin:   &authn.Session{Account: &db.Account{ID: account("adm"), Role: "admin"}, Token: "tok", Data: fresh},
		manager: &authn.Session{Account: &db.Account{ID: managerID, Role: "user"}, Token: "tok", Data: fresh},
		user:    userID,
	}
}

func (f *destinationFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.base.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *destinationFixture) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := f.base.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// oidcApp registers an OIDC client the manager is assigned to, with one
// stored consent from the fixture's user.
func (f *destinationFixture) oidcApp(t *testing.T, requireConsent bool) string {
	t.Helper()
	clientID := "dest-" + f.suffix + "-" + strconv.FormatBool(requireConsent)
	f.exec(t, `INSERT INTO oidc_client (client_id, display_name, redirect_uris, allowed_scopes, require_consent)
		VALUES ($1, 'App', ARRAY['https://rp.example.test/cb'], ARRAY['openid'], $2)`, clientID, requireConsent)
	t.Cleanup(func() {
		_, _ = f.base.pool.Exec(context.Background(), `DELETE FROM oidc_client WHERE client_id = $1`, clientID)
	})
	f.exec(t, `INSERT INTO oidc_client_manager (client_id, account_id) VALUES ($1, $2)`, clientID, f.manager.Account.ID)
	f.exec(t, `INSERT INTO oidc_consent (account_id, client_id, granted_scopes) VALUES ($1, $2, ARRAY['openid'])`, f.user, clientID)
	return clientID
}

func (f *destinationFixture) putOIDC(t *testing.T, sess *authn.Session, clientID string, requireConsent bool, redirects ...string) int {
	t.Helper()
	raw, _ := json.Marshal(redirects)
	body := `{"displayName":"App","redirectUris":` + string(raw) + `,"postLogoutRedirectUris":[],"allowedScopes":["openid"],"requireConsent":` + strconv.FormatBool(requireConsent) + `,"disabled":false}`
	rr := httptest.NewRecorder()
	f.s.handleUpdateOIDCApplicationHTTP(rr, withClientID(reqWithSession(http.MethodPut, "/api/prohibitorum/oidc-applications/"+clientID, body, "", sess), clientID))
	return rr.Code
}

// TestManagerCannotDecideConsentSkipPostgres: an assigned manager can neither
// turn the consent screen off nor on, nor change where an application that
// skips it sends its codes; the admin can (PHB-220).
func TestManagerCannotDecideConsentSkipPostgres(t *testing.T) {
	f := newDestinationFixture(t)
	asking := f.oidcApp(t, true)
	if code := f.putOIDC(t, f.manager, asking, false, "https://rp.example.test/cb"); code != http.StatusForbidden {
		t.Fatalf("manager turning consent off: status = %d, want 403", code)
	}
	trusted := f.oidcApp(t, false)
	if code := f.putOIDC(t, f.manager, trusted, true, "https://rp.example.test/cb"); code != http.StatusForbidden {
		t.Fatalf("manager turning consent on: status = %d, want 403", code)
	}
	if code := f.putOIDC(t, f.manager, trusted, false, "https://evil.example/cb"); code != http.StatusForbidden {
		t.Fatalf("manager re-pointing a trusted app: status = %d, want 403", code)
	}
	var uris []string
	if err := f.base.pool.QueryRow(context.Background(), `SELECT redirect_uris FROM oidc_client WHERE client_id = $1`, trusted).Scan(&uris); err != nil {
		t.Fatal(err)
	}
	if len(uris) != 1 || uris[0] != "https://rp.example.test/cb" {
		t.Fatalf("trusted app redirect_uris = %v after a refused write", uris)
	}
	if code := f.putOIDC(t, f.manager, trusted, false, "https://rp.example.test/cb"); code != http.StatusOK {
		t.Fatalf("manager saving a trusted app unchanged: status = %d, want 200", code)
	}
	if code := f.putOIDC(t, f.admin, trusted, false, "https://moved.example.test/cb"); code != http.StatusOK {
		t.Fatalf("admin re-pointing a trusted app: status = %d, want 200", code)
	}
}

// TestNewRedirectHostDropsConsentsPostgres: a consent names the host the
// codes go to, so a new host drops the application's consents in the same
// write; another path on a known host keeps them (PHB-226).
func TestNewRedirectHostDropsConsentsPostgres(t *testing.T) {
	f := newDestinationFixture(t)
	clientID := f.oidcApp(t, true)
	consents := func() int {
		return f.count(t, `SELECT count(*) FROM oidc_consent WHERE client_id = $1`, clientID)
	}
	if code := f.putOIDC(t, f.manager, clientID, true, "https://rp.example.test/cb", "https://rp.example.test/other"); code != http.StatusOK {
		t.Fatalf("same host: status = %d", code)
	}
	if consents() != 1 {
		t.Fatal("a new path on a known host dropped the consent")
	}
	if code := f.putOIDC(t, f.manager, clientID, true, "https://evil.example/cb"); code != http.StatusOK {
		t.Fatalf("new host: status = %d", code)
	}
	if consents() != 0 {
		t.Fatal("the consent outlived a new redirect host")
	}
}

// TestManagerCannotMoveForwardAuthHostPostgres: a forward-auth app never asks
// for consent, so only the admin moves its host (PHB-220).
func TestManagerCannotMoveForwardAuthHostPostgres(t *testing.T) {
	f := newDestinationFixture(t)
	clientID := "dest-fa-" + f.suffix
	host := "app-" + f.suffix + ".example.test"
	f.exec(t, `INSERT INTO oidc_client (client_id, display_name, redirect_uris, allowed_scopes, forward_auth_enabled, forward_auth_host, client_auth_method, require_pkce)
		VALUES ($1, 'FA', ARRAY['https://`+host+`/_prohibitorum/callback'], ARRAY['openid'], true, $2, 'none', true)`, clientID, host)
	t.Cleanup(func() {
		_, _ = f.base.pool.Exec(context.Background(), `DELETE FROM oidc_client WHERE client_id = $1`, clientID)
	})
	f.exec(t, `INSERT INTO oidc_client_manager (client_id, account_id) VALUES ($1, $2)`, clientID, f.manager.Account.ID)
	put := func(sess *authn.Session, host string) int {
		rr := httptest.NewRecorder()
		body := `{"displayName":"FA","host":"` + host + `"}`
		f.s.handleUpdateForwardAuthAppHTTP(rr, withClientID(reqWithSession(http.MethodPut, "/api/prohibitorum/forward-auth-apps/"+clientID, body, "", sess), clientID))
		return rr.Code
	}
	if code := put(f.manager, "evil-"+f.suffix+".example.test"); code != http.StatusForbidden {
		t.Fatalf("manager moving the host: status = %d, want 403", code)
	}
	if code := put(f.manager, host); code != http.StatusOK {
		t.Fatalf("manager renaming with the same host: status = %d, want 200", code)
	}
	if code := put(f.admin, "moved-"+f.suffix+".example.test"); code != http.StatusOK {
		t.Fatalf("admin moving the host: status = %d, want 200", code)
	}
}

// TestSAMLDestinationChangesDropConsentsPostgres: a new ACS host or a newly
// released attribute drops the SP's consents; an unchanged map and a known
// host keep them (PHB-226).
func TestSAMLDestinationChangesDropConsentsPostgres(t *testing.T) {
	f := newDestinationFixture(t)
	ctx := context.Background()
	entityID := "https://sp-" + f.suffix + ".example.test/metadata"
	var spID int64
	if err := f.base.pool.QueryRow(ctx, `INSERT INTO saml_sp (entity_id, display_name, attribute_map)
		VALUES ($1, 'SP', '[{"name":"uid","name_format":"","source":"username","multi":false}]'::jsonb) RETURNING id`, entityID).Scan(&spID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.base.pool.Exec(context.Background(), `DELETE FROM saml_sp WHERE id = $1`, spID) })
	f.exec(t, `INSERT INTO saml_sp_acs (sp_id, idx, binding, location, is_default) VALUES ($1, 0, 'urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST', 'https://sp.example.test/acs', true)`, spID)
	f.exec(t, `INSERT INTO saml_sp_manager (saml_sp_id, account_id) VALUES ($1, $2)`, spID, f.manager.Account.ID)
	id := strconv.FormatInt(spID, 10)
	consent := func() {
		f.exec(t, `INSERT INTO saml_consent (account_id, sp_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, f.user, spID)
	}
	consents := func() int {
		return f.count(t, `SELECT count(*) FROM saml_consent WHERE sp_id = $1`, spID)
	}
	update := func(attributeMap string) {
		t.Helper()
		body := `{"displayName":"SP","nameIdFormat":"urn:oasis:names:tc:SAML:2.0:nameid-format:persistent","attributeMap":` + attributeMap + `,"requireSignedAuthnRequest":false,"allowIdpInitiated":false}`
		rr := httptest.NewRecorder()
		f.s.handleUpdateSAMLApplicationHTTP(rr, withPathParam(reqWithSession(http.MethodPut, "/api/prohibitorum/saml-applications/"+id, body, "", f.manager), "id", id))
		if rr.Code != http.StatusOK {
			t.Fatalf("update: status = %d; body %s", rr.Code, rr.Body.String())
		}
	}
	reingest := func(acs string) {
		t.Helper()
		metadata := `<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="` + entityID + `"><SPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"><AssertionConsumerService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="` + acs + `" index="0"/></SPSSODescriptor></EntityDescriptor>`
		raw, _ := json.Marshal(map[string]string{"metadataXml": metadata})
		rr := httptest.NewRecorder()
		f.s.handleReingestSAMLApplicationHTTP(rr, withPathParam(reqWithSession(http.MethodPost, "/api/prohibitorum/saml-applications/"+id+"/reingest-metadata", string(raw), "", f.manager), "id", id))
		if rr.Code != http.StatusOK {
			t.Fatalf("reingest: status = %d; body %s", rr.Code, rr.Body.String())
		}
	}

	consent()
	update(`[{"name":"uid","name_format":"","source":"username","multi":false}]`)
	if consents() != 1 {
		t.Fatal("an unchanged attribute map dropped the consent")
	}
	update(`[{"name":"uid","name_format":"","source":"username","multi":false},{"name":"mail","name_format":"","source":"email","multi":false}]`)
	if consents() != 0 {
		t.Fatal("the consent outlived a newly released attribute")
	}
	consent()
	update(`[{"name":"uid","name_format":"","source":"attributes.clearance","multi":false},{"name":"mail","name_format":"","source":"email","multi":false}]`)
	if consents() != 0 {
		t.Fatal("the consent outlived an attribute re-pointed at another field")
	}

	consent()
	reingest("https://sp.example.test/acs2")
	if consents() != 1 {
		t.Fatal("a new ACS path on a known host dropped the consent")
	}
	reingest("https://evil.example/acs")
	if consents() != 0 {
		t.Fatal("the consent outlived a new ACS host")
	}
}
