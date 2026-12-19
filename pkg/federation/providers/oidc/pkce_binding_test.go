package oidc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	federationcore "prohibitorum/pkg/federation"
)

// TestConfigPKCEOffNeedsVerifiableIDToken covers PHB-271 at save time: plain
// is gone, and off is accepted only where an ID token can be verified, since
// its nonce is then the only thing binding the code to the flow.
func TestConfigPKCEOffNeedsVerifiableIDToken(t *testing.T) {
	jwksNoneUserinfo := Endpoints{UserInfo: new("https://issuer.example/userinfo"), JWKS: new(jwksNone)}
	withOpenID := []string{"openid", "profile", "email"}
	for _, test := range []struct {
		name      string
		pkce      string
		endpoints Endpoints
		scopes    []string
		ok        bool
	}{
		{"S256", "S256", Endpoints{}, withOpenID, true},
		{"off with discovered JWKS", "off", Endpoints{}, withOpenID, true},
		{"S256 with JWKS none", "S256", jwksNoneUserinfo, withOpenID, true},
		{"off with JWKS none", "off", jwksNoneUserinfo, withOpenID, false},
		{"off without the openid scope", "off", Endpoints{}, []string{"profile"}, false},
		{"S256 without the openid scope", "S256", Endpoints{}, []string{"profile"}, true},
		{"plain", "plain", Endpoints{}, withOpenID, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := testConfig(t)
			c.PKCEMethod = test.pkce
			c.Endpoints = test.endpoints
			c.Scopes = test.scopes
			if err := validateConfig(c); (err == nil) != test.ok {
				t.Fatalf("err = %v, want ok=%v", err, test.ok)
			}
		})
	}
}

// TestAdapterPKCEOffWithoutIDTokenFails covers PHB-271 at sign-in: with PKCE
// off, a token response without an id_token fails instead of falling back to
// UserInfo, where nothing would show the code was issued for this flow.
func TestAdapterPKCEOffWithoutIDTokenFails(t *testing.T) {
	store := federationcore.NewSecretStore(map[int][]byte{1: make([]byte, 32)})
	secret, err := store.SealProviderSecret([]byte("client-secret"), 7, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		pkce     string
		fallback bool
	}{{"off", false}, {"S256", true}} {
		t.Run(test.pkce, func(t *testing.T) {
			config := strings.Replace(string(adapterTestConfig("https://issuer.test", false)), `"pkceMethod":"S256"`, `"pkceMethod":"`+test.pkce+`"`, 1)
			if !strings.Contains(config, `"pkceMethod":"`+test.pkce+`"`) {
				t.Fatalf("config rewrite failed: %s", config)
			}
			provider := federationcore.Provider{ID: 7, Slug: "corp", Protocol: Protocol, Config: json.RawMessage(config), Secret: secret, SecretStatus: "valid"}
			client := &adapterFakeClient{
				tokens:      &Tokens{AccessToken: "victim-code-token", TokenType: "Bearer"},
				rawUserInfo: map[string]any{"sub": "victim", "preferred_username": "victim", "name": "Victim"},
			}
			adapter := NewAdapter(store)
			adapter.resolveConfig = func(_ context.Context, c Config) (ResolvedConfig, error) {
				return ResolvedConfig{Issuer: c.IssuerURL, AuthorizationEndpoint: c.IssuerURL + "/auth", TokenEndpoint: c.IssuerURL + "/token", JWKSEndpoint: c.IssuerURL + "/keys", PKCEMethod: c.PKCEMethod, TokenAuthMethod: "client_secret_basic", Scopes: c.Scopes}, nil
			}
			adapter.newClient = func(context.Context, Config, ResolvedConfig, string, string) (clientAPI, error) {
				return client, nil
			}
			state, _, err := adapter.Begin(context.Background(), provider, federationcore.BeginContext{Intent: federationcore.IntentLogin, FlowID: "flow", CallbackURL: "https://idp.test/callback"})
			if err != nil {
				t.Fatal(err)
			}
			result, err := adapter.Advance(context.Background(), provider, state, federationcore.ActionInput{Kind: federationcore.ActionRedirect, Code: "injected-code"})
			if test.fallback {
				if err != nil || result.Identity == nil || !result.Identity.UserInfoFallback {
					t.Fatalf("S256 UserInfo fallback: identity=%+v err=%v", result.Identity, err)
				}
				return
			}
			if reason, ok := federationcore.FailureReasonOf(err); !ok || reason != federationcore.FailureUpstreamNoIdentity {
				t.Fatalf("err = %v, want upstream_identity_unavailable", err)
			}
			if result.Identity != nil {
				t.Fatalf("identity from UserInfo with PKCE off: %+v", result.Identity)
			}
		})
	}
}
