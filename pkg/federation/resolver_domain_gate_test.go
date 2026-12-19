package federation_test

import (
	"context"
	"encoding/json"
	"testing"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/db"
	federationoidc "prohibitorum/pkg/federation"
)

// TestResolve_DomainGateRequiresVerifiedEmail covers PHB-213: with
// allowedDomains set, an address the upstream has not verified does not pass
// the gate even when requireVerifiedEmail is off, so a self-typed company
// address provisions nothing.
func TestResolve_DomainGateRequiresVerifiedEmail(t *testing.T) {
	q := newFakeModesQueries()
	a := &recordingAudit{}
	idp := newIDP(federationoidc.ModeAutoProvision)
	var cfg map[string]any
	if err := json.Unmarshal(idpConfig([]string{"corp.example"}, "", "", ""), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["requireVerifiedEmail"] = false
	idp.Config, _ = json.Marshal(cfg)

	tok := goodTokens()
	tok.Subject = "outsider-sub"
	tok.Email = new("outsider@corp.example")
	tok.EmailVerified = false
	tok.EmailVerificationSupported = true
	tok.Username = "mallory"

	_, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "email_not_verified" {
		t.Fatalf("Resolve error = %v, want email_not_verified", err)
	}
	if len(q.insertedAccounts) != 0 {
		t.Fatalf("provisioned %d accounts from an unverified address", len(q.insertedAccounts))
	}

	// The same address, verified by the upstream, still passes.
	tok.EmailVerified = true
	if _, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil); err != nil {
		t.Fatalf("verified company address rejected: %v", err)
	}
}

// TestResolve_OutOfDomainAddressNotAbsorbedOnSignIn covers PHB-215: an
// existing identity whose upstream address moved outside allowedDomains still
// signs in, but the address is not taken as a verified account address.
func TestResolve_OutOfDomainAddressNotAbsorbedOnSignIn(t *testing.T) {
	idp := newIDP(federationoidc.ModeAutoProvision)
	idp.Config = idpConfig([]string{"partner.com"}, "", "", "")

	q := newFakeModesQueries()
	q.identityErr = nil
	q.identityResult = db.AccountIdentity{
		ID: 901, AccountID: 77, UpstreamIdpID: 42,
		UpstreamIss: "https://issuer.example/", UpstreamSub: "sub-1",
	}
	q.accountByIDResults[77] = db.Account{ID: 77, Username: "partneruser", DisplayName: "Partner"}
	a := &recordingAudit{}

	tok := goodTokens()
	tok.Email = new("ceo@host.com")
	tok.EmailVerified = true

	out, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil)
	if err != nil {
		t.Fatalf("existing identity could not sign in: %v", err)
	}
	if out.AccountID != 77 {
		t.Fatalf("account = %d", out.AccountID)
	}
	for _, row := range q.emailRows {
		if row.AccountID == 77 && row.Address == "ceo@host.com" {
			t.Fatalf("out-of-domain address absorbed: %+v", row)
		}
	}
	skipped := false
	for _, rec := range a.snapshot() {
		if rec.Detail["reason"] == "domain_not_allowed" && rec.Detail["address"] == "ceo@host.com" {
			skipped = true
		}
	}
	if !skipped {
		t.Fatalf("no domain_not_allowed audit for the skipped address: %+v", a.snapshot())
	}

	// An address on the allowed domain is still absorbed.
	tok.Email = new("someone@partner.com")
	if _, err := federationoidc.Resolve(context.Background(), q, a, idp, tok, nil); err != nil {
		t.Fatal(err)
	}
	absorbed := false
	for _, row := range q.emailRows {
		if row.AccountID == 77 && row.Address == "someone@partner.com" && row.VerifiedAt.Valid {
			absorbed = true
		}
	}
	if !absorbed {
		t.Fatal("in-domain address was not absorbed")
	}
}
