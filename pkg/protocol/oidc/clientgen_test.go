package oidc

import (
	"context"
	"errors"
	"testing"

	"prohibitorum/pkg/credential/password"
)

func TestClientGenConfidential(t *testing.T) {
	params, secret, err := BuildClientParams(ClientOptions{
		ClientID:     "c",
		RedirectURIs: []string{"https://rp/cb"},
		RequirePKCE:  true,
	})
	if err != nil {
		t.Fatalf("BuildClientParams: %v", err)
	}
	if secret == "" {
		t.Fatal("expected non-empty plaintext secret for confidential client")
	}
	if !params.ClientSecretHash.Valid {
		t.Fatal("expected ClientSecretHash.Valid == true for confidential client")
	}
	if ok, err := password.VerifyRaw(context.Background(), secret, params.ClientSecretHash.String); !ok || err != nil {
		t.Fatal("plaintext secret did not verify against stored hash")
	}
	if params.ClientAuthMethod != "client_secret" {
		t.Fatalf("ClientAuthMethod = %q, want client_secret", params.ClientAuthMethod)
	}
	if !params.RequirePkce {
		t.Fatal("expected RequirePkce == true")
	}
	wantScopes := []string{"openid", "profile"}
	if len(params.AllowedScopes) != len(wantScopes) {
		t.Fatalf("AllowedScopes = %v, want %v", params.AllowedScopes, wantScopes)
	}
	for i := range wantScopes {
		if params.AllowedScopes[i] != wantScopes[i] {
			t.Fatalf("AllowedScopes = %v, want %v", params.AllowedScopes, wantScopes)
		}
	}
	if len(params.AllowedCodeChallengeMethods) != 1 || params.AllowedCodeChallengeMethods[0] != "S256" {
		t.Fatalf("AllowedCodeChallengeMethods = %v, want [S256]", params.AllowedCodeChallengeMethods)
	}
}

func TestClientGenPublic(t *testing.T) {
	params, secret, err := BuildClientParams(ClientOptions{
		ClientID:     "c",
		RedirectURIs: []string{"https://rp/cb"},
		Public:       true,
		RequirePKCE:  true,
	})
	if err != nil {
		t.Fatalf("BuildClientParams: %v", err)
	}
	if secret != "" {
		t.Fatalf("expected empty plaintext secret for public client, got %q", secret)
	}
	if params.ClientSecretHash.Valid {
		t.Fatal("expected ClientSecretHash.Valid == false for public client")
	}
	if params.ClientAuthMethod != "none" {
		t.Fatalf("ClientAuthMethod = %q, want none", params.ClientAuthMethod)
	}
	if !params.RequirePkce {
		t.Fatal("expected RequirePkce == true for public client")
	}
}

func TestClientGenCustomScopesAndConsent(t *testing.T) {
	params, _, err := BuildClientParams(ClientOptions{
		ClientID:       "c",
		RedirectURIs:   []string{"https://rp/cb"},
		Scopes:         []string{"openid", "email", "groups"},
		RequireConsent: true,
	})
	if err != nil {
		t.Fatalf("BuildClientParams: %v", err)
	}
	want := []string{"openid", "email", "groups"}
	if len(params.AllowedScopes) != len(want) {
		t.Fatalf("AllowedScopes = %v, want %v", params.AllowedScopes, want)
	}
	for i := range want {
		if params.AllowedScopes[i] != want[i] {
			t.Fatalf("AllowedScopes = %v, want %v", params.AllowedScopes, want)
		}
	}
	if !params.RequireConsent {
		t.Fatal("expected RequireConsent == true")
	}
}

// TestClientGenPostLogoutDefaultsEmpty verifies that when no post-logout
// redirect URIs are supplied, PostLogoutRedirectUris is a non-nil empty slice
// rather than nil. A nil slice marshals to SQL NULL via pgx and violates the
// post_logout_redirect_uris NOT NULL constraint, crashing `oidc-client create`
// for any client created without --post-logout-redirect-uri.
func TestClientGenPostLogoutDefaultsEmpty(t *testing.T) {
	params, _, err := BuildClientParams(ClientOptions{
		ClientID:     "c",
		RedirectURIs: []string{"https://rp/cb"},
	})
	if err != nil {
		t.Fatalf("BuildClientParams: %v", err)
	}
	if params.PostLogoutRedirectUris == nil {
		t.Fatal("PostLogoutRedirectUris is nil; want non-nil empty slice (NOT NULL constraint)")
	}
	if len(params.PostLogoutRedirectUris) != 0 {
		t.Fatalf("PostLogoutRedirectUris = %v, want empty", params.PostLogoutRedirectUris)
	}
}

// TestClientGenPublicCannotOptOutOfPKCE: the create path must refuse a public
// client that wants require_pkce = false — the DB CHECK would reject the row,
// but the caller deserves the error before any write happens.
func TestClientGenPublicCannotOptOutOfPKCE(t *testing.T) {
	_, _, err := BuildClientParams(ClientOptions{
		ClientID:     "c",
		RedirectURIs: []string{"https://rp/cb"},
		Public:       true,
		RequirePKCE:  false,
	})
	if err == nil {
		t.Fatal("expected error for public client with RequirePKCE = false, got nil")
	}
}

// TestClientGenConfidentialMayOptOutOfPKCE: the relaxation this card ships —
// a confidential client may store require_pkce = false and the params must
// carry exactly the operator's choice.
func TestClientGenConfidentialMayOptOutOfPKCE(t *testing.T) {
	params, secret, err := BuildClientParams(ClientOptions{
		ClientID:     "c",
		RedirectURIs: []string{"https://rp/cb"},
		RequirePKCE:  false,
	})
	if err != nil {
		t.Fatalf("BuildClientParams: %v", err)
	}
	if secret == "" {
		t.Fatal("expected non-empty plaintext secret for confidential client")
	}
	if params.RequirePkce {
		t.Fatal("expected RequirePkce == false")
	}
	if params.ClientAuthMethod != "client_secret" {
		t.Fatalf("ClientAuthMethod = %q, want client_secret", params.ClientAuthMethod)
	}
}

func TestClientGenValidation(t *testing.T) {
	if _, _, err := BuildClientParams(ClientOptions{RedirectURIs: []string{"https://rp/cb"}}); err == nil {
		t.Fatal("expected error when ClientID is missing")
	}
	if _, _, err := BuildClientParams(ClientOptions{ClientID: "c"}); err == nil {
		t.Fatal("expected error when RedirectURIs is empty")
	}
}

func TestClientGenSecretsAreUnique(t *testing.T) {
	opts := ClientOptions{ClientID: "c", RedirectURIs: []string{"https://rp/cb"}}
	_, s1, err := BuildClientParams(opts)
	if err != nil {
		t.Fatalf("BuildClientParams: %v", err)
	}
	_, s2, err := BuildClientParams(opts)
	if err != nil {
		t.Fatalf("BuildClientParams: %v", err)
	}
	if s1 == s2 {
		t.Fatal("expected two confidential builds to produce different secrets")
	}
}

// Every create path (CLI, admin API, forward-auth) refuses a redirect or
// post-logout URI that cannot work (PHB-270).
func TestClientGenRefusesUnusableRedirectURIs(t *testing.T) {
	for name, opts := range map[string]ClientOptions{
		"redirect":    {ClientID: "c", RedirectURIs: []string{"https://rp.example.com/cb#frag"}, RequirePKCE: true},
		"post-logout": {ClientID: "c", RedirectURIs: []string{"https://rp.example.com/cb"}, PostLogoutRedirectURIs: []string{"javascript:alert(1)"}, RequirePKCE: true},
	} {
		if _, _, err := BuildClientParams(opts); !errors.Is(err, ErrInvalidRedirectURI) {
			t.Errorf("%s: err = %v, want ErrInvalidRedirectURI", name, err)
		}
	}
}
