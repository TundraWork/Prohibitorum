package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	federationcore "prohibitorum/pkg/federation"
)

const (
	Protocol       = "oidc"
	clientCacheTTL = 15 * time.Minute
)

type Definition struct{}

func (Definition) Protocol() string { return Protocol }
func (Definition) Descriptor() federationcore.Descriptor {
	return federationcore.Descriptor{Protocol: Protocol, SearchFields: []federationcore.SearchField{
		{Key: "subject", Operators: []federationcore.SearchOperator{federationcore.SearchExact}},
		{Key: "email", Operators: []federationcore.SearchOperator{federationcore.SearchExact, federationcore.SearchPrefix, federationcore.SearchContains}},
	}, RequiresSecret: false}
}
func (Definition) ValidateConfig(raw json.RawMessage) error {
	config, err := decodeConfig(raw)
	if err != nil {
		return err
	}
	return validateConfig(config)
}
func (Definition) ValidateSecret(raw json.RawMessage, secret []byte) error {
	config, err := decodeConfig(raw)
	if err != nil {
		return err
	}
	if config.TokenAuthMethod != "none" && len(secret) == 0 {
		return errors.New("federation/oidc: client secret is required")
	}
	return nil
}
func (d Definition) Ready(provider federationcore.Provider) bool {
	if provider.Protocol != Protocol || d.ValidateConfig(provider.Config) != nil {
		return false
	}
	config, _ := decodeConfig(provider.Config)
	return config.TokenAuthMethod == "none" || (provider.Secret != nil && (provider.SecretStatus == "configured" || provider.SecretStatus == "valid"))
}

// RelaysFragment mirrors what Begin snapshots: an implicit response type puts
// the whole authorization response in the fragment, every other setting
// (including a snapshot written before responseType existed) answers in the
// query.
func (Definition) RelaysFragment(provider federationcore.Provider) bool {
	if provider.Protocol != Protocol {
		return false
	}
	config, err := decodeConfig(provider.Config)
	if err != nil {
		return false
	}
	return ResolvedConfig{ResponseType: config.responseType()}.implicitFlow()
}

type clientAPI interface {
	Issuer() string
	TokenEndpoint() string
	AuthURL(state, nonce, challenge string) string
	ImplicitAuthURL(state, nonce, responseType string) string
	Exchange(ctx context.Context, code, verifier, issuer, nonce string) (*Tokens, error)
	VerifyImplicit(ctx context.Context, idToken, accessToken, issuer, nonce string) (*Tokens, error)
	UserInfo(ctx context.Context, accessToken, subject string) (map[string]any, error)
	UserInfoRaw(ctx context.Context, accessToken, tokenType string) (map[string]any, error)
}

type clientWrapper struct{ client *Client }

func (c clientWrapper) Issuer() string        { return c.client.Issuer() }
func (c clientWrapper) TokenEndpoint() string { return c.client.TokenEndpoint() }
func (c clientWrapper) AuthURL(state, nonce, challenge string) string {
	return c.client.AuthURL(state, nonce, challenge)
}
func (c clientWrapper) ImplicitAuthURL(state, nonce, responseType string) string {
	return c.client.ImplicitAuthURL(state, nonce, responseType)
}
func (c clientWrapper) Exchange(ctx context.Context, code, verifier, issuer, nonce string) (*Tokens, error) {
	return c.client.Exchange(ctx, code, verifier, issuer, nonce)
}
func (c clientWrapper) VerifyImplicit(ctx context.Context, idToken, accessToken, issuer, nonce string) (*Tokens, error) {
	return c.client.VerifyImplicit(ctx, idToken, accessToken, issuer, nonce)
}
func (c clientWrapper) UserInfo(ctx context.Context, accessToken, subject string) (map[string]any, error) {
	return c.client.UserInfo(ctx, accessToken, subject)
}
func (c clientWrapper) UserInfoRaw(ctx context.Context, accessToken, tokenType string) (map[string]any, error) {
	return c.client.UserInfoRaw(ctx, accessToken, tokenType)
}

type clientCacheKey struct {
	slug        string
	identity    string
	callbackURL string
	snapshot    string
}
type cachedClient struct {
	client    clientAPI
	resolved  ResolvedConfig
	expiresAt time.Time
}

type Adapter struct {
	secrets       *federationcore.SecretStore
	newClient     func(context.Context, Config, ResolvedConfig, string, string) (clientAPI, error)
	resolveConfig func(context.Context, Config) (ResolvedConfig, error)
	clientCache   sync.Map
	cacheTTL      time.Duration
	now           func() time.Time
}

func NewAdapter(secrets *federationcore.SecretStore) *Adapter {
	adapter := &Adapter{secrets: secrets, cacheTTL: clientCacheTTL, now: time.Now, resolveConfig: ResolveConfig}
	adapter.newClient = func(ctx context.Context, config Config, resolved ResolvedConfig, secret, callbackURL string) (clientAPI, error) {
		client, err := NewClient(ctx, config.ClientID, secret, callbackURL, resolved, nil, config.AllowPrivateNetwork)
		if err != nil {
			return nil, err
		}
		return clientWrapper{client: client}, nil
	}
	return adapter
}

func (*Adapter) Protocol() string { return Protocol }

type adapterState struct {
	Identity     string         `json:"identity"`
	Resolved     ResolvedConfig `json:"resolved"`
	CallbackURL  string         `json:"callbackUrl"`
	ExpectedIss  string         `json:"expectedIssuer"`
	TokenURL     string         `json:"tokenEndpoint"`
	Nonce        string         `json:"nonce"`
	CodeVerifier string         `json:"codeVerifier,omitempty"`
	// Implicit marks a public-client flow (response_type=id_token) whose
	// front-channel id_token is the whole identity: no code exchange, no
	// userinfo, no access token. It also relaxes the Advance-time token
	// endpoint drift check — the flow never dials the token endpoint.
	Implicit bool `json:"implicit,omitempty"`
}

type avatarReference struct {
	client       clientAPI
	accessToken  string
	subject      string
	pictureClaim string
}

func (a *Adapter) Begin(ctx context.Context, provider federationcore.Provider, begin federationcore.BeginContext) (json.RawMessage, federationcore.NextAction, error) {
	config, client, resolved, err := a.client(ctx, provider, begin.CallbackURL, nil)
	if err != nil {
		return nil, federationcore.NextAction{}, err
	}
	nonce, err := randomB64(16)
	if err != nil {
		return nil, federationcore.NextAction{}, err
	}
	// An implicit provider authenticates from a front-channel response: the
	// id_token arrives in the redirect fragment, so there is no code, no PKCE
	// and no token endpoint round-trip. The token variant additionally
	// receives an access_token next to it.
	if responseType := resolved.implicitResponseType(); responseType != "" {
		state, err := json.Marshal(adapterState{Identity: providerIdentity(provider), Resolved: resolved, CallbackURL: begin.CallbackURL, ExpectedIss: client.Issuer(), TokenURL: client.TokenEndpoint(), Nonce: nonce, Implicit: true})
		if err != nil {
			return nil, federationcore.NextAction{}, err
		}
		return state, federationcore.NextAction{Kind: federationcore.ActionRedirect, URL: client.ImplicitAuthURL(begin.FlowID, nonce, responseType)}, nil
	}
	var verifier string
	if config.PKCEMethod != "off" {
		verifier, err = randomB64(32)
		if err != nil {
			return nil, federationcore.NextAction{}, err
		}
	}
	state, err := json.Marshal(adapterState{Identity: providerIdentity(provider), Resolved: resolved, CallbackURL: begin.CallbackURL, ExpectedIss: client.Issuer(), TokenURL: client.TokenEndpoint(), Nonce: nonce, CodeVerifier: verifier})
	if err != nil {
		return nil, federationcore.NextAction{}, err
	}
	challengeDigest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(challengeDigest[:])
	if config.PKCEMethod == "off" {
		challenge = ""
	}
	return state, federationcore.NextAction{Kind: federationcore.ActionRedirect, URL: client.AuthURL(begin.FlowID, nonce, challenge)}, nil
}

// implicitResponseType reports the front-channel response this provider
// authenticates through instead of a code exchange: "" is the code flow. A
// snapshot written before the setting existed has no response type and keeps
// the code flow.
func (r ResolvedConfig) implicitResponseType() string {
	if r.ResponseType == responseTypeIDToken || r.ResponseType == responseTypeIDTokenToken {
		return r.ResponseType
	}
	return ""
}

func (r ResolvedConfig) implicitFlow() bool {
	return r.implicitResponseType() != ""
}

func (a *Adapter) Advance(ctx context.Context, provider federationcore.Provider, raw json.RawMessage, input federationcore.ActionInput) (federationcore.AdvanceResult, error) {
	if input.Kind != federationcore.ActionRedirect {
		return federationcore.AdvanceResult{}, federationcore.NewFailure(federationcore.FailureStateInvalid, nil)
	}
	var state adapterState
	if err := json.Unmarshal(raw, &state); err != nil {
		return federationcore.AdvanceResult{}, federationcore.NewFailure(federationcore.FailureStateInvalid, nil)
	}
	if state.CallbackURL == "" || state.ExpectedIss == "" || state.Nonce == "" || state.Identity == "" || (!state.Implicit && state.Resolved.PKCEMethod != "off" && state.CodeVerifier == "") {
		return federationcore.AdvanceResult{}, federationcore.NewFailure(federationcore.FailureStateInvalid, nil)
	}
	if input.Issuer != "" && input.Issuer != state.ExpectedIss {
		return federationcore.AdvanceResult{}, federationcore.NewFailure(federationcore.FailureIssuerMismatch, map[string]any{
			"expected_iss": state.ExpectedIss,
			"got_iss":      input.Issuer,
		})
	}
	if state.Identity != providerIdentity(provider) {
		return federationcore.AdvanceResult{}, federationcore.NewFailure(federationcore.FailureStateInvalid, nil)
	}
	config, client, _, err := a.client(ctx, provider, state.CallbackURL, &state.Resolved)
	if err != nil {
		return federationcore.AdvanceResult{}, err
	}
	if client.Issuer() != state.ExpectedIss {
		return federationcore.AdvanceResult{}, federationcore.NewFailure(federationcore.FailureIssuerMismatch, map[string]any{
			"expected_iss": state.ExpectedIss,
			"got_iss":      client.Issuer(),
		})
	}
	// The implicit flow never dials the token endpoint, so its drift check
	// is meaningless; the issuer snapshot comparison above is the binding.
	if !state.Implicit && client.TokenEndpoint() != state.TokenURL {
		return federationcore.AdvanceResult{}, federationcore.NewFailure(federationcore.FailureTokenEndpointDrift, map[string]any{
			"expected": state.TokenURL,
			"got":      client.TokenEndpoint(),
		})
	}
	// The implicit flow's verified id_token takes the same identity path as
	// one from a token response. Only the id_token token response may carry
	// a front-channel access token: it is checked against the id_token's
	// at_hash, then serves the avatar exactly like a code-flow access token.
	// A plain id_token callback ignores any access_token in the query — the
	// response type snapshotted at Begin decides, not the callback — so an
	// injected token never reaches the verifier, userinfo or the avatar
	// fetch.
	var tokens *Tokens
	if state.Implicit {
		if input.IDToken == "" {
			return federationcore.AdvanceResult{}, federationcore.NewFailureWithCause(federationcore.FailureCodeExchange, nil, errors.New("federation/oidc: implicit callback carries no id_token"))
		}
		accessToken := ""
		if state.Resolved.ResponseType == responseTypeIDTokenToken {
			accessToken = input.AccessToken
		}
		tokens, err = client.VerifyImplicit(ctx, input.IDToken, accessToken, state.ExpectedIss, state.Nonce)
		if err != nil {
			return federationcore.AdvanceResult{}, federationcore.NewFailureWithCause(federationcore.FailureCodeExchange, nil, err)
		}
	} else {
		tokens, err = client.Exchange(ctx, input.Code, state.CodeVerifier, state.ExpectedIss, state.Nonce)
		if err != nil {
			// A form-encoded or unparseable token response means the upstream
			// gave back no usable identity at all; the raw text stays in the
			// operator log via the cause.
			if errors.Is(err, errUpstreamIdentityParse) {
				return federationcore.AdvanceResult{}, federationcore.NewFailureWithCause(federationcore.FailureUpstreamNoIdentity, nil, err)
			}
			return federationcore.AdvanceResult{}, federationcore.NewFailureWithCause(federationcore.FailureCodeExchange, nil, err)
		}
	}
	usernameClaim, displayClaim, emailClaim, pictureClaim := config.profileClaims()
	emailValue := ClaimString(tokens.Raw, emailClaim)
	var email *string
	if emailValue != "" {
		email = new(emailValue)
	}
	avatarURL := ClaimString(tokens.Raw, pictureClaim)

	// No id_token (GitHub OAuth App shape): authenticate through userinfo
	// instead. Issuer comes from the flow state snapshot — there is no iss
	// claim — and the subject comes from the configured subjectClaim, which
	// may point at a numeric claim like GitHub's id. Email verification stays
	// supported with email_verified defaulting to false, so
	// requireVerifiedEmail keeps enforcing its gate instead of being skipped.
	if tokens.IDToken == "" {
		// Without PKCE only the ID token's nonce ties the code to this
		// flow; a code exchanged without one may be someone else's.
		if state.Resolved.PKCEMethod == "off" {
			err := errors.New("federation/oidc: token response carries no id_token and PKCE is off")
			return federationcore.AdvanceResult{}, federationcore.NewFailureWithCause(federationcore.FailureUpstreamNoIdentity, nil, err)
		}
		claims, err := client.UserInfoRaw(ctx, tokens.AccessToken, tokens.TokenType)
		if err != nil {
			return federationcore.AdvanceResult{}, federationcore.NewFailureWithCause(federationcore.FailureUpstreamNoIdentity, nil, err)
		}
		subject := ClaimIdentifier(claims, config.SubjectClaim)
		if subject == "" {
			err := fmt.Errorf("%w: federation/oidc: userinfo carries no usable %q claim", errNoSubject, config.SubjectClaim)
			return federationcore.AdvanceResult{}, federationcore.NewFailureWithCause(federationcore.FailureUpstreamNoIdentity, nil, err)
		}
		emailValue := ClaimString(claims, emailClaim)
		var email *string
		if emailValue != "" {
			email = new(emailValue)
		}
		avatarURL := ClaimString(claims, pictureClaim)
		identity := &federationcore.VerifiedIdentity{
			Issuer: state.ExpectedIss, Subject: subject, Email: email,
			EmailVerified: emailClaim == standardEmailClaim && ClaimBool(claims, "email_verified"), EmailVerificationSupported: true,
			Username: ClaimString(claims, usernameClaim), DisplayName: ClaimString(claims, displayClaim),
			AvatarURL: avatarURL, UserInfoFallback: true,
		}
		return federationcore.AdvanceResult{
			Identity: identity,
			Avatar: &federationcore.AvatarDelivery{
				URL:                 avatarURL,
				AllowPrivateNetwork: config.AllowPrivateNetwork,
				BearerToken:         avatarBearerToken(config, tokens),
			},
		}, nil
	}

	identity := &federationcore.VerifiedIdentity{
		Issuer: tokens.Issuer, Subject: tokens.Subject, Email: email,
		EmailVerified: emailClaim == standardEmailClaim && tokens.EmailVerified, EmailVerificationSupported: true,
		Username: ClaimString(tokens.Raw, usernameClaim), DisplayName: ClaimString(tokens.Raw, displayClaim),
		AMR: append([]string(nil), tokens.AMR...), AvatarURL: avatarURL,
	}
	result := federationcore.AdvanceResult{
		Identity: identity,
		Avatar: &federationcore.AvatarDelivery{
			URL:                 avatarURL,
			AllowPrivateNetwork: config.AllowPrivateNetwork,
			BearerToken:         avatarBearerToken(config, tokens),
		},
	}
	if avatarURL == "" && tokens.AccessToken != "" {
		result.Avatar.Opaque = &avatarReference{
			client: client, accessToken: tokens.AccessToken,
			subject: tokens.Subject, pictureClaim: pictureClaim,
		}
	}
	return result, nil
}

// standardEmailClaim is the one claim email_verified speaks for (OIDC Core
// 5.1). An address read from any other claim, such as Entra's upn or a
// profile field the person edits, counts as unverified: the provider has
// vouched for nothing about it.
const standardEmailClaim = "email"

// profileClaims returns the claim names login maps into the username, display
// name, email and picture, with the OIDC defaults for unset overrides.
func (c Config) profileClaims() (username, displayName, email, picture string) {
	username, displayName, email, picture = c.UsernameClaim, c.DisplayNameClaim, c.EmailClaim, c.PictureClaim
	if username == "" {
		username = "preferred_username"
	}
	if displayName == "" {
		displayName = "name"
	}
	if email == "" {
		email = "email"
	}
	if picture == "" {
		picture = "picture"
	}
	return username, displayName, email, picture
}

func (a *Adapter) ResolveAvatar(ctx context.Context, _ federationcore.Provider, delivery federationcore.AvatarDelivery) (string, error) {
	if delivery.URL != "" {
		return delivery.URL, nil
	}
	reference, ok := delivery.Opaque.(*avatarReference)
	if !ok || reference.client == nil || reference.accessToken == "" || reference.subject == "" || reference.pictureClaim == "" {
		return "", errors.New("federation/oidc: invalid avatar reference")
	}
	userInfo, err := reference.client.UserInfo(ctx, reference.accessToken, reference.subject)
	if err != nil {
		return "", err
	}
	return ClaimString(userInfo, reference.pictureClaim), nil
}

// avatarBearerToken returns the access token the picture fetch should carry
// when the provider opts into authenticating it: the operator's explicit
// instruction to send this token, to whatever avatar URL the provider hands
// out. A provider without an access token (the implicit flow) gets nothing
// to send.
func avatarBearerToken(config Config, tokens *Tokens) string {
	if !config.AuthenticateAvatarFetch || tokens == nil || tokens.AccessToken == "" {
		return ""
	}
	return tokens.AccessToken
}

// InvalidateClientCache evicts every cached client for slug. Administrative
// provider updates call this after commit so policy/config changes take effect
// on the next flow rather than after the bounded cache window.
func (a *Adapter) InvalidateClientCache(slug string) {
	a.clientCache.Range(func(key, _ any) bool {
		if cacheKey, ok := key.(clientCacheKey); ok && cacheKey.slug == slug {
			a.clientCache.Delete(key)
		}
		return true
	})
}

// providerIdentity includes sealed ciphertext and nonce, including rotations
// under the same encryption key and updates observed by another process.
func providerIdentity(provider federationcore.Provider) string {
	raw, _ := json.Marshal(struct {
		ID     int64
		Slug   string
		Config json.RawMessage
		Secret *federationcore.SealedSecret
	}{provider.ID, provider.Slug, provider.Config, provider.Secret})
	digest := sha256.Sum256(raw)
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func (a *Adapter) client(ctx context.Context, provider federationcore.Provider, callbackURL string, snapshot *ResolvedConfig) (Config, clientAPI, ResolvedConfig, error) {
	config, err := decodeConfig(provider.Config)
	if err != nil {
		return Config{}, nil, ResolvedConfig{}, err
	}
	if err := validateConfig(config); err != nil {
		return Config{}, nil, ResolvedConfig{}, err
	}
	key := clientCacheKey{slug: provider.Slug, identity: providerIdentity(provider), callbackURL: callbackURL}
	if snapshot != nil {
		raw, _ := json.Marshal(snapshot)
		key.snapshot = string(raw)
	}
	if value, ok := a.clientCache.Load(key); ok {
		entry := value.(*cachedClient)
		if a.now().Before(entry.expiresAt) {
			return config, entry.client, entry.resolved, nil
		}
		a.clientCache.Delete(key)
	}
	config, secret, err := a.open(provider)
	if err != nil {
		return Config{}, nil, ResolvedConfig{}, err
	}
	var resolved ResolvedConfig
	if snapshot != nil {
		resolved = *snapshot
	} else {
		resolved, err = a.resolveConfig(ctx, config)
		if err != nil {
			return Config{}, nil, ResolvedConfig{}, err
		}
	}
	client, err := a.newClient(ctx, config, resolved, secret, callbackURL)
	if err != nil {
		return Config{}, nil, ResolvedConfig{}, err
	}
	entry := &cachedClient{client: client, resolved: resolved, expiresAt: a.now().Add(a.cacheTTL)}
	// Retire expired snapshots and obsolete config identities even when their
	// keys will never be looked up again after a rotation or discovery refresh.
	a.clientCache.Range(func(k, v any) bool {
		cachedKey := k.(clientCacheKey)
		cached := v.(*cachedClient)
		if !a.now().Before(cached.expiresAt) || (cachedKey.slug == provider.Slug && cachedKey.identity != key.identity) {
			a.clientCache.Delete(k)
		}
		return true
	})
	a.clientCache.Store(key, entry)
	if snapshot == nil {
		raw, _ := json.Marshal(resolved)
		key.snapshot = string(raw)
		a.clientCache.Store(key, entry)
	}
	return config, client, resolved, nil
}

func (a *Adapter) open(provider federationcore.Provider) (Config, string, error) {
	config, err := decodeConfig(provider.Config)
	if err != nil {
		return Config{}, "", err
	}
	if config.TokenAuthMethod == "none" {
		return config, "", nil
	}
	if provider.Secret == nil {
		return Config{}, "", errors.New("federation/oidc: provider secret is missing")
	}
	secret, err := a.secrets.OpenProviderSecret(*provider.Secret, provider.ID)
	if err != nil {
		return Config{}, "", err
	}
	if err := (Definition{}).ValidateSecret(provider.Config, secret); err != nil {
		return Config{}, "", err
	}
	return config, string(secret), nil
}

func randomB64(size int) (string, error) {
	bytes := make([]byte, size)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes), nil
}

var _ federationcore.Definition = Definition{}
var _ federationcore.Adapter = (*Adapter)(nil)
var _ federationcore.AvatarResolver = (*Adapter)(nil)
