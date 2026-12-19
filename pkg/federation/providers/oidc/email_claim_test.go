package oidc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	oidclib "github.com/zitadel/oidc/v3/pkg/oidc"

	federationcore "prohibitorum/pkg/federation"
)

// TestAdapterNonStandardEmailClaimIsUnverified covers PHB-214: email_verified
// speaks only for the standard email claim, so an address read from another
// claim (here a self-chosen preferred_username) is never marked verified, on
// both the ID token and the UserInfo path; the standard claim keeps its flag.
func TestAdapterNonStandardEmailClaimIsUnverified(t *testing.T) {
	store := federationcore.NewSecretStore(map[int][]byte{1: make([]byte, 32)})
	secret, err := store.SealProviderSecret([]byte("client-secret"), 7, 1)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(adapterTestConfig("https://issuer.test", false)),
		`"emailClaim":"email"`, `"emailClaim":"preferred_username"`, 1)
	if !strings.Contains(cfg, `"emailClaim":"preferred_username"`) {
		t.Fatalf("config rewrite failed: %s", cfg)
	}
	provider := federationcore.Provider{ID: 7, Slug: "kc", Protocol: Protocol, Config: json.RawMessage(cfg), Secret: secret, SecretStatus: "valid"}

	// Real projection path from a verified id_token's claims.
	claims := &oidclib.IDTokenClaims{}
	claims.Issuer = "https://issuer.test"
	claims.Subject = "attacker-sub"
	claims.PreferredUsername = "admin@corp.com" // self-chosen upstream username
	claims.Email = "me@attacker.test"           // attacker's own, really verified, email
	claims.EmailVerified = true
	tokens := tokensFromIDTokenClaims("jwt", "at", claims)

	resolve := func(_ context.Context, c Config) (ResolvedConfig, error) {
		return ResolvedConfig{Issuer: c.IssuerURL, AuthorizationEndpoint: c.IssuerURL + "/auth", TokenEndpoint: c.IssuerURL + "/token", JWKSEndpoint: c.IssuerURL + "/keys", PKCEMethod: c.PKCEMethod, TokenAuthMethod: "client_secret_basic", Scopes: c.Scopes}, nil
	}

	run := func(t *testing.T, provider federationcore.Provider, client *adapterFakeClient, wantEmail string, wantVerified bool) {
		adapter := NewAdapter(store)
		adapter.resolveConfig = resolve
		adapter.newClient = func(context.Context, Config, ResolvedConfig, string, string) (clientAPI, error) {
			return client, nil
		}
		state, _, err := adapter.Begin(context.Background(), provider, federationcore.BeginContext{Intent: federationcore.IntentLogin, FlowID: "flow", CallbackURL: "https://idp.test/callback"})
		if err != nil {
			t.Fatal(err)
		}
		result, err := adapter.Advance(context.Background(), provider, state, federationcore.ActionInput{Kind: federationcore.ActionRedirect, Code: "code"})
		if err != nil {
			t.Fatal(err)
		}
		id := result.Identity
		if id == nil || id.Email == nil {
			t.Fatalf("identity = %+v", id)
		}
		if *id.Email != wantEmail || id.EmailVerified != wantVerified {
			t.Fatalf("Email=%q EmailVerified=%v, want %q %v", *id.Email, id.EmailVerified, wantEmail, wantVerified)
		}
	}
	standard := provider
	standard.Config = adapterTestConfig("https://issuer.test", false)
	userinfo := map[string]any{"sub": "attacker-sub", "preferred_username": "admin@corp.com", "email": "me@attacker.test", "email_verified": true}

	t.Run("id_token", func(t *testing.T) {
		run(t, provider, &adapterFakeClient{tokens: tokens}, "admin@corp.com", false)
		run(t, standard, &adapterFakeClient{tokens: tokens}, "me@attacker.test", true)
	})
	t.Run("userinfo_fallback", func(t *testing.T) {
		run(t, provider, &adapterFakeClient{tokens: &Tokens{AccessToken: "at", TokenType: "Bearer"}, rawUserInfo: userinfo}, "admin@corp.com", false)
		run(t, standard, &adapterFakeClient{tokens: &Tokens{AccessToken: "at", TokenType: "Bearer"}, rawUserInfo: userinfo}, "me@attacker.test", true)
	})
}
