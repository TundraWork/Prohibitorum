package federation

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/kv"
)

type fakeProviderLoader struct {
	provider          Provider
	bySlugErr         error
	inviteErr         error
	byBindingProvider *Provider
}

func (s fakeProviderLoader) BySlug(context.Context, string) (Provider, error) {
	return s.provider, s.bySlugErr
}

func (s fakeProviderLoader) ByBinding(_ context.Context, id int64, slug, protocol string) (Provider, error) {
	if s.bySlugErr != nil {
		return Provider{}, s.bySlugErr
	}
	effective := s.provider
	if s.byBindingProvider != nil {
		effective = *s.byBindingProvider
	}
	if effective.ID != id || effective.Slug != slug || effective.Protocol != protocol {
		return Provider{}, ErrUnknownProvider
	}
	return effective, nil
}

func (s fakeProviderLoader) InviteProvider(context.Context, string, string) (Provider, error) {
	return s.provider, s.inviteErr
}

type serviceFakeAdapter struct {
	protocol       string
	beginState     json.RawMessage
	beginAction    NextAction
	beginContexts  []BeginContext
	advance        func(json.RawMessage, ActionInput) (AdvanceResult, error)
	advanceContext func(context.Context, json.RawMessage, ActionInput) (AdvanceResult, error)
	calls          int
}

func (a *serviceFakeAdapter) Protocol() string {
	if a.protocol != "" {
		return a.protocol
	}
	return "fake"
}

func (a *serviceFakeAdapter) Begin(_ context.Context, _ Provider, begin BeginContext) (json.RawMessage, NextAction, error) {
	a.calls++
	a.beginContexts = append(a.beginContexts, begin)
	return a.beginState, a.beginAction, nil
}

func (a *serviceFakeAdapter) Advance(ctx context.Context, _ Provider, state json.RawMessage, input ActionInput) (AdvanceResult, error) {
	a.calls++
	if a.advanceContext != nil {
		return a.advanceContext(ctx, state, input)
	}
	return a.advance(state, input)
}

type serviceFakeResolver struct {
	outcome         ResolveOutcome
	err             error
	calls           int
	resolveContexts []ResolveContext
}

func (r *serviceFakeResolver) ResolveIdentity(_ context.Context, _ Provider, _ VerifiedIdentity, resolution ResolveContext) (ResolveOutcome, error) {
	r.calls++
	r.resolveContexts = append(r.resolveContexts, resolution)
	return r.outcome, r.err
}

type serviceFakeEnrollmentIssuer struct {
	grant    EnrollmentGrant
	err      error
	calls    int
	provider Provider
	identity VerifiedIdentity
}

func (i *serviceFakeEnrollmentIssuer) Issue(_ context.Context, provider Provider, identity VerifiedIdentity) (EnrollmentGrant, error) {
	i.calls++
	i.provider = provider
	i.identity = identity
	return i.grant, i.err
}

func rejectingEnrollmentIssuer() *serviceFakeEnrollmentIssuer {
	return &serviceFakeEnrollmentIssuer{err: errors.New("unexpected enrollment issuance")}
}

type serviceFakeAvatar struct {
	calls    int
	accounts []int32
	delivery AvatarDelivery
}

func (a *serviceFakeAvatar) Refresh(_ context.Context, accountID int32, _ Provider, delivery AvatarDelivery, _ AvatarResolver) {
	a.calls++
	a.accounts = append(a.accounts, accountID)
	a.delivery = delivery
}

type serviceRecordingAudit struct {
	records []audit.Record
}

func (w *serviceRecordingAudit) Record(_ context.Context, record audit.Record) error {
	w.records = append(w.records, record)
	return nil
}

type failingRestoreStore struct {
	kv.Store
	failSetEx bool
}

func (s *failingRestoreStore) SetEx(ctx context.Context, key, value string, ttl time.Duration) error {
	if s.failSetEx {
		return errors.New("setex unavailable")
	}
	return s.Store.SetEx(ctx, key, value, ttl)
}

type setNXRecordingStore struct {
	kv.Store
	keys []string
}

func (s *setNXRecordingStore) SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	s.keys = append(s.keys, key)
	return s.Store.SetNX(ctx, key, value, ttl)
}

type contextRespectingStore struct {
	kv.Store
}

func (s *contextRespectingStore) Get(ctx context.Context, key string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.Store.Get(ctx, key)
}

func (s *contextRespectingStore) SetEx(ctx context.Context, key, value string, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.SetEx(ctx, key, value, ttl)
}

func (s *contextRespectingStore) SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return s.Store.SetNX(ctx, key, value, ttl)
}

func (s *contextRespectingStore) Pop(ctx context.Context, key string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.Store.Pop(ctx, key)
}

func (s *contextRespectingStore) CompareAndSwap(ctx context.Context, key, expectedValue, newValue string, ttl time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return s.Store.CompareAndSwap(ctx, key, expectedValue, newValue, ttl)
}

func (s *contextRespectingStore) CompareAndDelete(ctx context.Context, key, expectedValue string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return s.Store.CompareAndDelete(ctx, key, expectedValue)
}

type leaseLossStore struct {
	kv.Store
	leaseKey        string
	renewalAttempts chan struct{}
}

func (s *leaseLossStore) CompareAndSwap(ctx context.Context, key, expectedValue, newValue string, ttl time.Duration) (bool, error) {
	if key == s.leaseKey {
		select {
		case s.renewalAttempts <- struct{}{}:
		default:
		}
		return false, nil
	}
	return s.Store.CompareAndSwap(ctx, key, expectedValue, newValue, ttl)
}

type fencedDeleteGateStore struct {
	kv.Store
	entered chan struct{}
	proceed chan struct{}
	err     error
	setEx   int
}

func (s *fencedDeleteGateStore) FencedCompareAndDelete(ctx context.Context, fenceKey, fenceValue, key, expectedValue string) (bool, error) {
	close(s.entered)
	<-s.proceed
	if s.err != nil {
		return false, s.err
	}
	return s.Store.FencedCompareAndDelete(ctx, fenceKey, fenceValue, key, expectedValue)
}

func (s *fencedDeleteGateStore) SetEx(ctx context.Context, key, value string, ttl time.Duration) error {
	s.setEx++
	return s.Store.SetEx(ctx, key, value, ttl)
}

type serviceDefinition struct {
	ready bool
}

func (serviceDefinition) Protocol() string                             { return "fake" }
func (serviceDefinition) Descriptor() Descriptor                       { return descriptor("fake") }
func (serviceDefinition) ValidateConfig(json.RawMessage) error         { return nil }
func (serviceDefinition) ValidateSecret(json.RawMessage, []byte) error { return nil }
func (d serviceDefinition) Ready(Provider) bool                        { return d.ready }
func (serviceDefinition) RelaysFragment(Provider) bool                 { return false }

func newServiceHarness(t *testing.T) (*Service, *serviceFakeAdapter, *serviceFakeResolver, kv.Store) {
	t.Helper()
	registry := NewRegistry()
	definition := fakeDefinition{protocol: "fake", descriptor: descriptor("fake")}
	if err := registry.RegisterDefinition(definition); err != nil {
		t.Fatal(err)
	}
	adapter := &serviceFakeAdapter{beginState: json.RawMessage(`{"step":1}`), beginAction: NextAction{Kind: ActionRedirect, URL: "https://upstream.test"}}
	if err := registry.RegisterAdapter(adapter); err != nil {
		t.Fatal(err)
	}
	resolver := &serviceFakeResolver{outcome: ResolveOutcome{AccountID: 5, IdentityID: 8, ProviderID: 7, AMR: []string{"fake"}, Confirmed: true}}
	store := kv.NewMemoryStore()
	service := NewService(registry, fakeProviderLoader{provider: Provider{ID: 7, Slug: "corp", Protocol: "fake", Mode: ModeAutoProvision, AllowSignIn: true}}, store, resolver, ServiceConfig{StateTTL: time.Minute, PublicOrigin: "https://idp.test"})
	return service, adapter, resolver, store
}

func TestVRChatProofAuditTransitionsContainOnlyAllowlistedDetail(t *testing.T) {
	registry := NewRegistry()
	if err := registry.RegisterDefinition(fakeDefinition{protocol: "vrchat", descriptor: descriptor("vrchat")}); err != nil {
		t.Fatal(err)
	}
	adapter := &serviceFakeAdapter{
		protocol:    "vrchat",
		beginState:  json.RawMessage(`{"step":"identify"}`),
		beginAction: NextAction{Kind: ActionCollectIdentity},
	}
	adapter.advance = func(_ json.RawMessage, input ActionInput) (AdvanceResult, error) {
		switch input.Kind {
		case ActionCollectIdentity:
			return AdvanceResult{
				Next:  &NextAction{Kind: ActionPublishProof, Public: map[string]any{"proofUrl": "redacted", "profileUrl": "redacted"}},
				State: json.RawMessage(`{"step":"proof","proof_token":"secret"}`),
			}, nil
		case ActionPublishProof:
			return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "issuer", Subject: "subject", AMR: []string{"vrchat_profile"}}}, nil
		default:
			return AdvanceResult{}, NewFailure(FailureStateInvalid, nil)
		}
	}
	if err := registry.RegisterAdapter(adapter); err != nil {
		t.Fatal(err)
	}
	writer := &serviceRecordingAudit{}
	resolver := &serviceFakeResolver{outcome: ResolveOutcome{AccountID: 5, IdentityID: 8, ProviderID: 7, AMR: []string{"vrchat_profile"}, Confirmed: true}}
	provider := Provider{ID: 7, Slug: "social", Protocol: "vrchat", Mode: ModeInviteOnly, AllowSignIn: true}
	service := NewService(registry, fakeProviderLoader{provider: provider}, kv.NewMemoryStore(), resolver, ServiceConfig{StateTTL: time.Minute, PublicOrigin: "https://login.example.com", Audit: writer})
	begin, err := service.BeginPublic(context.Background(), provider.Slug, "/", false)
	if err != nil {
		t.Fatal(err)
	}
	request := AdvanceRequest{FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, CallbackRoute: CallbackRouteLocal, Input: ActionInput{Kind: ActionCollectIdentity}}
	if _, err := service.PrepareFlow(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	request.Input.Kind = ActionPublishProof
	if _, err := service.VerifyFlow(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if len(writer.records) != 2 {
		t.Fatalf("audit records = %#v", writer.records)
	}
	for index, wantEvent := range []string{"vrchat_proof_prepared", "vrchat_proof_verified"} {
		record := writer.records[index]
		if record.Event != wantEvent || len(record.Detail) != 2 || record.Detail["provider_slug"] != "social" || record.Detail["intent"] != "login" {
			t.Fatalf("record %d = %#v", index, record)
		}
	}
}

func newVRChatFailureAuditHarness(t *testing.T, resolveErr error) (*Service, AdvanceRequest, *serviceRecordingAudit, kv.Store, *serviceFakeAdapter, *serviceFakeResolver) {
	t.Helper()
	registry := NewRegistry()
	if err := registry.RegisterDefinition(fakeDefinition{protocol: "vrchat", descriptor: descriptor("vrchat")}); err != nil {
		t.Fatal(err)
	}
	adapter := &serviceFakeAdapter{
		protocol:    "vrchat",
		beginState:  json.RawMessage(`{"step":"proof","proof_token":"private"}`),
		beginAction: NextAction{Kind: ActionPublishProof, Public: map[string]any{"proofUrl": "private-url", "profileUrl": "private-profile"}},
		advance: func(json.RawMessage, ActionInput) (AdvanceResult, error) {
			return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "issuer", Subject: "subject", AMR: []string{"vrchat_profile"}}}, nil
		},
	}
	if err := registry.RegisterAdapter(adapter); err != nil {
		t.Fatal(err)
	}
	writer := &serviceRecordingAudit{}
	resolver := &serviceFakeResolver{err: resolveErr}
	provider := Provider{ID: 7, Slug: "social", Protocol: "vrchat", Mode: ModeInviteOnly, AllowSignIn: true}
	store := kv.NewMemoryStore()
	service := NewService(registry, fakeProviderLoader{provider: provider}, store, resolver, ServiceConfig{StateTTL: time.Minute, PublicOrigin: "https://login.example.com", Audit: writer})
	begin, err := service.BeginPublic(context.Background(), provider.Slug, "/", false)
	if err != nil {
		t.Fatal(err)
	}
	request := AdvanceRequest{FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, CallbackRoute: CallbackRouteLocal, Input: ActionInput{Kind: ActionPublishProof}}
	return service, request, writer, store, adapter, resolver
}

func TestVRChatProofResolverFailuresAreTerminal(t *testing.T) {
	tests := []struct {
		name         string
		resolveErr   error
		wantCategory string
	}{
		{name: "disabled known account", resolveErr: authn.ErrBadCredentials(), wantCategory: "bad_credentials"},
		{name: "unclassified resolution error", resolveErr: errors.New("resolver unavailable"), wantCategory: "resolution_failed"},
		{name: "database error", resolveErr: &pgconn.PgError{Code: "08006"}, wantCategory: "database_unavailable"},
		{name: "allowlisted flow failure once", resolveErr: NewFailure(FailureVRChatProofMissing, nil), wantCategory: "vrchat_proof_missing"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, request, writer, store, adapter, resolver := newVRChatFailureAuditHarness(t, test.resolveErr)
			if _, err := service.VerifyFlow(context.Background(), request); err == nil {
				t.Fatal("VerifyFlow unexpectedly succeeded")
			}
			if len(writer.records) != 1 {
				t.Fatalf("audit records = %#v", writer.records)
			}
			record := writer.records[0]
			if record.Event != "vrchat_proof_failed" || len(record.Detail) != 3 ||
				record.Detail["provider_slug"] != "social" || record.Detail["intent"] != "login" ||
				record.Detail["category"] != test.wantCategory {
				t.Fatalf("audit record = %#v", record)
			}
			// Login flows restore the KV state so the user can retry after a
			// transient resolution failure; only the enrollment path was
			// terminal.
			if _, err := store.Get(context.Background(), FlowKey(request.FlowID)); err != nil {
				t.Fatalf("resolver failure discarded retryable login flow: %v", err)
			}
			adapterCalls := adapter.calls
			if _, err := service.VerifyFlow(context.Background(), request); err == nil {
				t.Fatal("retry unexpectedly succeeded with the same resolver error")
			}
			if resolver.calls != 2 || adapter.calls != adapterCalls+1 {
				t.Fatalf("retry calls: resolver=%d adapter=%d (before retry resolver=1 adapter=%d)", resolver.calls, adapter.calls, adapterCalls)
			}
		})
	}
}

func TestVRChatProofWrongLocalActionAuditCategory(t *testing.T) {
	service, request, writer, _, _, _ := newVRChatFailureAuditHarness(t, nil)
	request.CallbackRoute = CallbackRouteLocal
	request.ProviderSlug = ""
	request.Protocol = ""
	request.Input.Kind = ActionCollectIdentity
	if _, err := service.VerifyFlow(context.Background(), request); authn.AsAuthError(err).Code != "federation_action_invalid" {
		t.Fatalf("error = %v", err)
	}
	if len(writer.records) != 1 {
		t.Fatalf("audit records = %#v", writer.records)
	}
	record := writer.records[0]
	if record.Event != "vrchat_proof_failed" || len(record.Detail) != 3 ||
		record.Detail["provider_slug"] != "social" || record.Detail["intent"] != "login" ||
		record.Detail["category"] != "action_invalid" {
		t.Fatalf("audit record = %#v", record)
	}
	for _, forbidden := range []string{"proof_token", "proofUrl", "profileUrl", "adapter_state"} {
		if _, exists := record.Detail[forbidden]; exists {
			t.Fatalf("audit detail leaked %q: %#v", forbidden, record.Detail)
		}
	}
}

func TestServiceBeginPublicDispatchesSignInIntent(t *testing.T) {
	tests := []struct {
		name        string
		protocol    string
		mode        string
		allowSignIn bool
		wantIntent  Intent
		wantErr     bool
	}{
		{name: "OIDC remains login", protocol: "oidc", mode: ModeAutoProvision, allowSignIn: true, wantIntent: IntentLogin},
		{name: "Steam remains login", protocol: "steam", mode: ModeAutoProvision, allowSignIn: true, wantIntent: IntentLogin},
		{name: "VRChat with sign-in on logs in", protocol: "vrchat", mode: ModeInviteOnly, allowSignIn: true, wantIntent: IntentLogin},
		{name: "sign-in off rejects login", protocol: "oidc", mode: ModeInviteOnly, allowSignIn: false, wantErr: true},
		{name: "VRChat sign-in off rejects login", protocol: "vrchat", mode: ModeInviteOnly, allowSignIn: false, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			registry := NewRegistry()
			if err := registry.RegisterDefinition(fakeDefinition{protocol: test.protocol, descriptor: descriptor(test.protocol)}); err != nil {
				t.Fatal(err)
			}
			adapter := &serviceFakeAdapter{
				protocol: test.protocol, beginState: json.RawMessage(`{"step":1}`),
				beginAction: NextAction{Kind: ActionRedirect, URL: "https://upstream.test"},
			}
			if test.protocol == "vrchat" {
				adapter.beginAction = NextAction{Kind: ActionCollectIdentity}
			}
			if err := registry.RegisterAdapter(adapter); err != nil {
				t.Fatal(err)
			}
			provider := Provider{ID: 7, Slug: "corp", Protocol: test.protocol, Mode: test.mode, AllowSignIn: test.allowSignIn}
			store := kv.NewMemoryStore()
			service := NewService(registry, fakeProviderLoader{provider: provider}, store, &serviceFakeResolver{}, ServiceConfig{StateTTL: time.Minute, PublicOrigin: "https://idp.test"})

			begin, err := service.BeginPublic(context.Background(), provider.Slug, "/return", false)
			if test.wantErr {
				if err == nil {
					t.Fatal("BeginPublic succeeded")
				}
				if authn.AsAuthError(err).Code != "federation_sign_in_disabled" {
					t.Fatalf("error = %v, want federation_sign_in_disabled", err)
				}
				if adapter.calls != 0 {
					t.Fatalf("rejected provider reached adapter %d times", adapter.calls)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			raw, err := store.Get(context.Background(), FlowKey(begin.FlowID))
			if err != nil {
				t.Fatal(err)
			}
			state, err := DecodeFlowState(raw)
			if err != nil {
				t.Fatal(err)
			}
			if state.Intent != test.wantIntent {
				t.Fatalf("Intent = %q, want %q", state.Intent, test.wantIntent)
			}
			if len(adapter.beginContexts) != 1 || adapter.beginContexts[0].Intent != test.wantIntent {
				t.Fatalf("adapter begin contexts = %+v", adapter.beginContexts)
			}
		})
	}
}

func TestServiceBeginPublicRememberReachesCompletion(t *testing.T) {
	registry := NewRegistry()
	if err := registry.RegisterDefinition(fakeDefinition{protocol: "oidc", descriptor: descriptor("oidc")}); err != nil {
		t.Fatal(err)
	}
	adapter := &serviceFakeAdapter{
		protocol: "oidc", beginState: json.RawMessage(`{"step":1}`),
		beginAction: NextAction{Kind: ActionRedirect, URL: "https://upstream.test"},
		advance: func(json.RawMessage, ActionInput) (AdvanceResult, error) {
			return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "https://upstream.test", Subject: "sub-1", AMR: []string{"federated"}}}, nil
		},
	}
	if err := registry.RegisterAdapter(adapter); err != nil {
		t.Fatal(err)
	}
	provider := Provider{ID: 7, Slug: "corp", Protocol: "oidc", Mode: ModeAutoProvision, AllowSignIn: true}
	store := kv.NewMemoryStore()
	resolver := &serviceFakeResolver{outcome: ResolveOutcome{AccountID: 9, IdentityID: 8, Confirmed: true}}
	service := NewService(registry, fakeProviderLoader{provider: provider}, store, resolver, ServiceConfig{StateTTL: time.Minute, PublicOrigin: "https://idp.test"})

	for _, remember := range []bool{true, false} {
		begin, err := service.BeginPublic(context.Background(), provider.Slug, "/return", remember)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := store.Get(context.Background(), FlowKey(begin.FlowID))
		if err != nil {
			t.Fatal(err)
		}
		state, err := DecodeFlowState(raw)
		if err != nil {
			t.Fatal(err)
		}
		if state.Remember != remember {
			t.Fatalf("state.Remember = %v, want %v", state.Remember, remember)
		}
		completion, err := service.VerifyFlow(context.Background(), AdvanceRequest{
			FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
			ProviderSlug: provider.Slug, Protocol: provider.Protocol,
			CallbackRoute: CallbackRoutePublic,
			Input:         ActionInput{Kind: ActionRedirect, Code: "c"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if completion.Remember != remember {
			t.Fatalf("completion.Remember = %v, want %v", completion.Remember, remember)
		}
	}
}

func TestServiceBeginLinkAndInviteNeverRemember(t *testing.T) {
	for _, tc := range []struct {
		name  string
		begin func(*Service, string) error
	}{
		{"link", func(s *Service, slug string) error {
			_, err := s.BeginLink(context.Background(), slug, "/return", 9, "sess")
			return err
		}},
		{"invite", func(s *Service, slug string) error {
			_, err := s.BeginInvite(context.Background(), "enroll-token", slug, "/return")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := NewRegistry()
			if err := registry.RegisterDefinition(fakeDefinition{protocol: "oidc", descriptor: descriptor("oidc")}); err != nil {
				t.Fatal(err)
			}
			adapter := &serviceFakeAdapter{
				protocol: "oidc", beginState: json.RawMessage(`{"step":1}`),
				beginAction: NextAction{Kind: ActionRedirect, URL: "https://upstream.test"},
			}
			if err := registry.RegisterAdapter(adapter); err != nil {
				t.Fatal(err)
			}
			provider := Provider{ID: 7, Slug: "corp", Protocol: "oidc", Mode: ModeInviteOnly, AllowSignIn: true}
			store := kv.NewMemoryStore()
			loader := fakeProviderLoader{provider: provider}
			service := NewService(registry, loader, store, &serviceFakeResolver{}, ServiceConfig{StateTTL: time.Minute, PublicOrigin: "https://idp.test"})
			if err := tc.begin(service, provider.Slug); err != nil {
				t.Fatal(err)
			}
			// The single stashed flow must carry Remember=false.
			entries, err := store.ScanEntries(context.Background(), "federation:flow:*", 0, 10)
			if err != nil || len(entries.Entries) != 1 {
				t.Fatalf("scan flows: %d err %v", len(entries.Entries), err)
			}
			state, err := DecodeFlowState(entries.Entries[0].Value)
			if err != nil {
				t.Fatal(err)
			}
			if state.Remember {
				t.Fatal("non-login begin stored Remember=true")
			}
		})
	}
}

func TestCompletionVariantsAreMutuallyExclusive(t *testing.T) {
	grant := EnrollmentGrant{Token: "opaque-token"}
	tests := []struct {
		name       string
		completion CompletionResult
		wantErr    bool
	}{
		{name: "valid invite enrollment grant", completion: CompletionResult{Intent: IntentInvite, Enrollment: &grant}},
		{name: "invite enrollment missing token", completion: CompletionResult{Intent: IntentInvite, Enrollment: &EnrollmentGrant{}}, wantErr: true},
		{name: "invite enrollment with account", completion: CompletionResult{Intent: IntentInvite, AccountID: 9, Enrollment: &grant}, wantErr: true},
		{name: "login with enrollment", completion: CompletionResult{Intent: IntentLogin, AccountID: 9, Enrollment: &grant}, wantErr: true},
		{name: "valid login", completion: CompletionResult{Intent: IntentLogin, AccountID: 9}},
		{name: "unknown intent", completion: CompletionResult{Intent: "unknown", AccountID: 9}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.completion.Validate()
			if test.wantErr && err == nil {
				t.Fatal("invalid completion accepted")
			}
			if !test.wantErr && err != nil {
				t.Fatalf("valid completion rejected: %v", err)
			}
		})
	}
}

func TestServiceVRChatLoginWithSignInIssuesSessionOutcome(t *testing.T) {
	registry := NewRegistry()
	if err := registry.RegisterDefinition(fakeDefinition{protocol: "vrchat", descriptor: descriptor("vrchat")}); err != nil {
		t.Fatal(err)
	}
	identity := VerifiedIdentity{
		Issuer: "https://vrchat.com", Subject: "usr_123", DisplayName: "VR User",
		AMR: []string{"vrchat_profile"}, AvatarURL: "https://api.vrchat.cloud/avatar.png",
		UpstreamData: map[string]string{"userId": "usr_123"},
	}
	adapter := &serviceFakeAdapter{
		protocol: "vrchat", beginState: json.RawMessage(`{"step":"proof"}`),
		beginAction: NextAction{Kind: ActionPublishProof, Public: map[string]any{"proofUrl": "redacted", "profileUrl": "redacted"}},
		advance: func(json.RawMessage, ActionInput) (AdvanceResult, error) {
			return AdvanceResult{Identity: &identity, Avatar: &AvatarDelivery{URL: identity.AvatarURL}}, nil
		},
	}
	if err := registry.RegisterAdapter(adapter); err != nil {
		t.Fatal(err)
	}
	provider := Provider{ID: 7, Slug: "vrchat", Protocol: "vrchat", Mode: ModeInviteOnly, AllowSignIn: true}
	outcome := ResolveOutcome{AccountID: 5, IdentityID: 8, ProviderID: 7, AMR: []string{"vrchat_profile"}, Confirmed: true}
	resolver := &serviceFakeResolver{outcome: outcome}
	avatar := &serviceFakeAvatar{}
	store := kv.NewMemoryStore()
	service := NewService(registry, fakeProviderLoader{provider: provider}, store, resolver, ServiceConfig{StateTTL: time.Minute, PublicOrigin: "https://idp.test"})
	service.SetAvatarManager(avatar)

	begin, err := service.BeginPublic(context.Background(), provider.Slug, "/return", false)
	if err != nil {
		t.Fatal(err)
	}
	request := AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, CallbackRoute: CallbackRouteLocal,
		Input: ActionInput{Kind: ActionPublishProof},
	}
	completion, err := service.VerifyFlow(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if completion.Intent != IntentLogin || completion.Enrollment != nil || completion.AccountID != outcome.AccountID || !completion.Confirmed {
		t.Fatalf("completion = %+v", completion)
	}
	if resolver.calls != 1 || avatar.calls != 1 {
		t.Fatalf("resolver=%d avatar=%d, want 1 each", resolver.calls, avatar.calls)
	}
	if _, err := service.VerifyFlow(context.Background(), request); err == nil {
		t.Fatal("replayed verify succeeded")
	}
	if resolver.calls != 1 {
		t.Fatalf("replay reached resolver %d times", resolver.calls)
	}
}

func TestServiceVerifyFlowRejectsLoginWhenSignInDisabledMidFlight(t *testing.T) {
	registry := NewRegistry()
	if err := registry.RegisterDefinition(fakeDefinition{protocol: "vrchat", descriptor: descriptor("vrchat")}); err != nil {
		t.Fatal(err)
	}
	adapter := &serviceFakeAdapter{
		protocol: "vrchat", beginState: json.RawMessage(`{"step":"proof"}`),
		beginAction: NextAction{Kind: ActionPublishProof, Public: map[string]any{"proofUrl": "redacted", "profileUrl": "redacted"}},
		advance: func(json.RawMessage, ActionInput) (AdvanceResult, error) {
			return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "https://vrchat.com", Subject: "usr_123"}}, nil
		},
	}
	if err := registry.RegisterAdapter(adapter); err != nil {
		t.Fatal(err)
	}
	// The loader answers allow_sign_in=false on the verification re-read: the
	// switch flipped while the user sat at the provider.
	provider := Provider{ID: 7, Slug: "vrchat", Protocol: "vrchat", Mode: ModeInviteOnly, AllowSignIn: true}
	flipped := provider
	flipped.AllowSignIn = false
	loader := fakeProviderLoader{provider: provider}
	loader.byBindingProvider = &flipped
	store := kv.NewMemoryStore()
	service := NewService(registry, loader, store, &serviceFakeResolver{}, ServiceConfig{StateTTL: time.Minute, PublicOrigin: "https://idp.test"})
	begin, err := service.BeginPublic(context.Background(), provider.Slug, "/", false)
	if err != nil {
		t.Fatal(err)
	}
	request := AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
		CallbackRoute: CallbackRouteLocal, Input: ActionInput{Kind: ActionPublishProof},
	}
	_, err = service.VerifyFlow(context.Background(), request)
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "federation_sign_in_disabled" {
		t.Fatalf("error = %v, want federation_sign_in_disabled", err)
	}
}

func TestServiceBeginStoresExactBindings(t *testing.T) {
	tests := []struct {
		name       string
		intent     Intent
		returnTo   string
		begin      func(*Service) (*BeginResult, error)
		accountID  *int32
		sessionID  string
		enrollment string
	}{
		{
			name: "login", intent: IntentLogin, returnTo: "/me",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginPublic(context.Background(), "corp", "/me", false)
			},
		},
		{
			name: "link", intent: IntentLink, returnTo: "/identities",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginLink(context.Background(), "corp", "/identities", 9, "session-1")
			},
			accountID: new(int32(9)), sessionID: "session-1",
		},
		{
			name: "invite", intent: IntentInvite, returnTo: "/welcome",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginInvite(context.Background(), "invite-token", "", "/welcome")
			},
			enrollment: "invite-token",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, adapter, _, store := newServiceHarness(t)
			begin, err := test.begin(service)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := store.Get(context.Background(), FlowKey(begin.FlowID))
			if err != nil {
				t.Fatal(err)
			}
			state, err := DecodeFlowState(raw)
			if err != nil {
				t.Fatal(err)
			}
			if state.Intent != test.intent || state.ProviderID != 7 || state.ProviderSlug != "corp" ||
				state.Protocol != "fake" || state.ReturnTo != test.returnTo ||
				state.LinkSessionID != test.sessionID || state.EnrollmentToken != test.enrollment {
				t.Fatalf("stored bindings = %+v", state)
			}
			if test.accountID == nil && state.LinkAccountID != nil ||
				test.accountID != nil && (state.LinkAccountID == nil || *state.LinkAccountID != *test.accountID) {
				t.Fatalf("stored link account = %v, want %v", state.LinkAccountID, test.accountID)
			}
			if state.BrowserDigest == begin.BrowserToken || !BrowserBindingOK(state.BrowserDigest, begin.BrowserToken) {
				t.Fatal("browser token was not hashed and bound")
			}
			if string(state.AdapterState) != `{"step":1}` || state.CurrentAction.URL != begin.Action.URL {
				t.Fatalf("stored adapter projection = %+v", state)
			}
			if len(adapter.beginContexts) != 1 {
				t.Fatalf("adapter begin calls = %d", len(adapter.beginContexts))
			}
			ctx := adapter.beginContexts[0]
			if ctx.Intent != test.intent || ctx.ReturnTo != test.returnTo ||
				ctx.LinkSessionID != test.sessionID || ctx.EnrollmentToken != test.enrollment {
				t.Fatalf("adapter begin context = %+v", ctx)
			}
		})
	}
}

func TestServiceReadFlowProjectsPersistedLocalActionAfterBindings(t *testing.T) {
	service, adapter, _, store := newServiceHarness(t)
	adapter.beginAction = NextAction{Kind: ActionCollectIdentity, Public: map[string]any{"prompt": "handle"}}
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	view, err := service.ReadFlow(context.Background(), FlowReadRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, CallbackRoute: CallbackRouteLocal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if view.Action.Kind != ActionCollectIdentity || view.Action.Public["prompt"] != "handle" ||
		view.ProviderSlug != "corp" || view.ProviderDisplayName != "" || view.Protocol != "fake" || view.ExpiresAt.IsZero() {
		t.Fatalf("view = %+v", view)
	}

	raw, err := store.Get(context.Background(), FlowKey(begin.FlowID))
	if err != nil {
		t.Fatal(err)
	}
	state, err := DecodeFlowState(raw)
	if err != nil {
		t.Fatal(err)
	}
	state.ProviderID++
	tampered, err := state.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetEx(context.Background(), FlowKey(begin.FlowID), tampered, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReadFlow(context.Background(), FlowReadRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, CallbackRoute: CallbackRouteLocal,
	}); authn.AsAuthError(err).Code != "federation_state_invalid" {
		t.Fatalf("tampered provider binding error = %v", err)
	}
}

func TestServiceReadFlowRequiresLinkAccountAndSessionBinding(t *testing.T) {
	service, _, _, _ := newServiceHarness(t)
	begin, err := service.BeginLink(context.Background(), "corp", "/", 9, "session-1")
	if err != nil {
		t.Fatal(err)
	}
	for name, request := range map[string]FlowReadRequest{
		"missing":      {FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, CallbackRoute: CallbackRouteLocal},
		"account swap": {FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, CallbackRoute: CallbackRouteLocal, AccountID: new(int32(10)), SessionID: "session-1"},
		"session swap": {FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, CallbackRoute: CallbackRouteLocal, AccountID: new(int32(9)), SessionID: "session-2"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := service.ReadFlow(context.Background(), request); authn.AsAuthError(err).Code != "federation_state_invalid" {
				t.Fatalf("error = %v", err)
			}
		})
	}
	if _, err := service.ReadFlow(context.Background(), FlowReadRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, CallbackRoute: CallbackRouteLocal,
		AccountID: new(int32(9)), SessionID: "session-1",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestServiceRejectsRouteActionAndLinkBindingMismatch(t *testing.T) {
	service, _, _, _ := newServiceHarness(t)
	begin, err := service.BeginLink(context.Background(), "corp", "/", 9, "session-1")
	if err != nil {
		t.Fatal(err)
	}
	base := AdvanceRequest{FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRouteLink, AccountID: new(int32(9)), SessionID: "session-1", Input: ActionInput{Kind: ActionRedirect}}
	for name, mutate := range map[string]func(*AdvanceRequest){
		"slug":     func(r *AdvanceRequest) { r.ProviderSlug = "other" },
		"protocol": func(r *AdvanceRequest) { r.Protocol = "other" },
		"action":   func(r *AdvanceRequest) { r.Input.Kind = ActionPublishProof },
		"account":  func(r *AdvanceRequest) { r.AccountID = new(int32(10)) },
		"session":  func(r *AdvanceRequest) { r.SessionID = "session-2" },
	} {
		t.Run(name, func(t *testing.T) {
			request := base
			mutate(&request)
			if _, err := service.AdvanceCallback(context.Background(), request); err == nil {
				t.Fatal("mismatch accepted")
			}
		})
	}
}

func TestServiceNonTerminalAdvanceReplacesStateAndAction(t *testing.T) {
	service, adapter, resolver, _ := newServiceHarness(t)
	adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
		return AdvanceResult{State: json.RawMessage(`{"step":2}`), Next: &NextAction{Kind: ActionPublishProof, Public: map[string]any{"proof": "abc"}}}, nil
	}
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	view, err := service.PrepareFlow(context.Background(), AdvanceRequest{FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect}})
	if err != nil {
		t.Fatal(err)
	}
	if view.Action.Kind != ActionPublishProof || view.Action.Public["requiresLocalUsername"] != nil {
		t.Fatalf("action = %+v", view.Action)
	}
	if resolver.calls != 0 {
		t.Fatal("non-terminal prepare resolved identity")
	}
}

// TestServicePrepareDoesNotRevealKnownIdentities covers PHB-244: prepare runs
// before the caller has proven the profile is theirs, so it neither looks the
// identity up nor tells the caller whether an account would be created.
func TestServicePrepareDoesNotRevealKnownIdentities(t *testing.T) {
	tests := []struct {
		name    string
		begin   func(*Service) (*BeginResult, error)
		request func(*BeginResult) AdvanceRequest
	}{
		{
			name: "login",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginPublic(context.Background(), "corp", "/", false)
			},
			request: func(begin *BeginResult) AdvanceRequest {
				return AdvanceRequest{
					FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
					ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect},
				}
			},
		},
		{
			name: "invite",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginInvite(context.Background(), "invite-token", "", "/")
			},
			request: func(begin *BeginResult) AdvanceRequest {
				return AdvanceRequest{
					FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
					ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect},
				}
			},
		},
		{
			name: "link",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginLink(context.Background(), "corp", "/", 9, "session-1")
			},
			request: func(begin *BeginResult) AdvanceRequest {
				return AdvanceRequest{
					FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
					ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRouteLink, AccountID: new(int32(9)), SessionID: "session-1",
					Input: ActionInput{Kind: ActionRedirect},
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, adapter, resolver, _ := newServiceHarness(t)
			adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
				return AdvanceResult{
					State: json.RawMessage(`{"step":2}`),
					Next:  &NextAction{Kind: ActionPublishProof, Public: map[string]any{"proof": "abc"}},
				}, nil
			}
			begin, err := test.begin(service)
			if err != nil {
				t.Fatal(err)
			}
			view, err := service.PrepareFlow(context.Background(), test.request(begin))
			if err != nil {
				t.Fatal(err)
			}
			if _, prompted := view.Action.Public["requiresLocalUsername"]; prompted {
				t.Fatalf("prepare answered whether the identity is known: %+v", view.Action)
			}
			if resolver.calls != 0 {
				t.Fatalf("resolver calls = %d before the proof", resolver.calls)
			}
		})
	}
}

// A failure at a local step (a VRChat proof not yet visible) leaves the flow
// for another try; only the successful verify consumes it.
func TestServiceLocalStepFailureRestoresAndCommitConsumes(t *testing.T) {
	service, adapter, resolver, store := newServiceHarness(t)
	adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
		return AdvanceResult{}, errors.New("upstream temporary")
	}
	adapter.beginAction = NextAction{Kind: ActionPublishProof, Public: map[string]any{"proof": "abc"}}
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	key := FlowKey(begin.FlowID)
	before, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	beforeTTL, err := store.TTL(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	request := AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
		ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionPublishProof},
	}
	if _, err := service.VerifyFlow(context.Background(), request); err == nil {
		t.Fatal("adapter failure accepted")
	}
	after, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatalf("flow not restored: %v", err)
	}
	afterTTL, err := store.TTL(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if after != before || afterTTL > beforeTTL {
		t.Fatalf("restored flow changed: rawEqual=%v ttlBefore=%d ttlAfter=%d", after == before, beforeTTL, afterTTL)
	}

	adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
		return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "iss", Subject: "sub", AMR: []string{"fake"}}}, nil
	}
	completion, err := service.VerifyFlow(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if completion.AccountID != 5 || completion.ProviderSlug != "corp" {
		t.Fatalf("completion = %+v", completion)
	}
	if resolver.calls != 1 {
		t.Fatalf("resolver calls = %d", resolver.calls)
	}
	if _, err := service.VerifyFlow(context.Background(), request); err == nil {
		t.Fatal("terminal flow replayed")
	}
}

func TestServicePrepareFailuresPreserveExactFlow(t *testing.T) {
	service, adapter, _, store := newServiceHarness(t)
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	key := FlowKey(begin.FlowID)
	before, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	request := AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
		ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect},
	}

	adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
		return AdvanceResult{}, errors.New("adapter failed")
	}
	if _, err := service.PrepareFlow(context.Background(), request); err == nil {
		t.Fatal("adapter failure accepted")
	}
	afterAdapter, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if afterAdapter != before {
		t.Fatal("adapter failure changed persisted flow")
	}

}

func TestServiceLocalStepResolverFailureRestoresExactFlow(t *testing.T) {
	service, adapter, resolver, store := newServiceHarness(t)
	adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
		return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "iss", Subject: "sub"}}, nil
	}
	resolver.err = errors.New("transaction rolled back")
	adapter.beginAction = NextAction{Kind: ActionPublishProof, Public: map[string]any{"proof": "abc"}}
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	key := FlowKey(begin.FlowID)
	before, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	request := AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
		ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionPublishProof},
	}
	if _, err := service.VerifyFlow(context.Background(), request); err == nil {
		t.Fatal("resolver failure accepted")
	}
	after, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatal("rolled-back resolver failure changed persisted flow")
	}
}

// A redirect flow cannot prompt for a username, and the upstream response it
// carried is spent, so even this error leaves it consumed.
func TestServiceRedirectLocalUsernameErrorConsumesFlow(t *testing.T) {
	service, adapter, resolver, store := newServiceHarness(t)
	adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
		return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "iss", Subject: "sub"}}, nil
	}
	resolver.err = ErrLocalUsernameRequired
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	key := FlowKey(begin.FlowID)

	_, err = service.VerifyFlow(context.Background(), AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
		ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic,
		Input: ActionInput{Kind: ActionRedirect},
	})
	if !errors.Is(err, ErrLocalUsernameRequired) {
		t.Fatalf("VerifyFlow error = %v, want ErrLocalUsernameRequired", err)
	}
	if len(resolver.resolveContexts) != 1 || resolver.resolveContexts[0].RequireLocalUsername {
		t.Fatalf("redirect resolution context requested a local username: %+v", resolver.resolveContexts)
	}
	if _, err := store.Get(context.Background(), key); !errors.Is(err, kv.ErrKeyNotFound) {
		t.Fatalf("redirect flow survived a failed verify: %v", err)
	}
}

func TestServiceRestoreFailureReturnsKVUnavailableAndConsumesFlow(t *testing.T) {
	service, adapter, _, baseStore := newServiceHarness(t)
	adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
		return AdvanceResult{}, errors.New("adapter failed")
	}
	adapter.beginAction = NextAction{Kind: ActionPublishProof, Public: map[string]any{"proof": "abc"}}
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	service.kv = &failingRestoreStore{Store: baseStore, failSetEx: true}
	request := AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
		ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionPublishProof},
	}
	if _, err := service.VerifyFlow(context.Background(), request); !errors.Is(err, ErrKVUnavailable) {
		t.Fatalf("VerifyFlow error = %v, want kv unavailable", err)
	}
	if _, err := baseStore.Get(context.Background(), FlowKey(begin.FlowID)); !errors.Is(err, kv.ErrKeyNotFound) {
		t.Fatalf("flow survived failed restoration: %v", err)
	}
}

func TestServiceRejectsUnavailableProvidersBeforeAdapterCall(t *testing.T) {
	provider := Provider{ID: 7, Slug: "corp", Protocol: "fake", Mode: ModeAutoProvision, AllowSignIn: true}
	tests := []struct {
		name       string
		loader     fakeProviderLoader
		definition serviceDefinition
	}{
		{
			name:       "unknown",
			loader:     fakeProviderLoader{provider: provider, bySlugErr: ErrUnknownProvider},
			definition: serviceDefinition{ready: true},
		},
		{
			name: "disabled",
			loader: fakeProviderLoader{provider: func() Provider {
				disabled := provider
				disabled.Disabled = true
				return disabled
			}()},
			definition: serviceDefinition{ready: true},
		},
		{
			name:       "unready",
			loader:     fakeProviderLoader{provider: provider},
			definition: serviceDefinition{ready: false},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			registry := NewRegistry()
			if err := registry.RegisterDefinition(test.definition); err != nil {
				t.Fatal(err)
			}
			adapter := &serviceFakeAdapter{
				beginState:  json.RawMessage(`{"step":1}`),
				beginAction: NextAction{Kind: ActionRedirect, URL: "https://upstream.test"},
			}
			if err := registry.RegisterAdapter(adapter); err != nil {
				t.Fatal(err)
			}
			service := NewService(registry, test.loader, kv.NewMemoryStore(), &serviceFakeResolver{}, ServiceConfig{})
			if _, err := service.BeginPublic(context.Background(), "corp", "/", false); err == nil {
				t.Fatal("unavailable provider began a flow")
			}
			if adapter.calls != 0 {
				t.Fatalf("adapter called %d times", adapter.calls)
			}
		})
	}
}

func TestServiceDisabledInviteOnlyProviderStaysOpaqueBeforeModeGate(t *testing.T) {
	service, adapter, _, _ := newServiceHarness(t)
	service.providers = fakeProviderLoader{provider: Provider{
		ID: 7, Slug: "corp", Protocol: "fake", Mode: ModeInviteOnly, Disabled: true,
	}}

	_, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if !errors.Is(err, ErrUnknownProvider) {
		t.Fatalf("BeginPublic error = %v, want opaque ErrUnknownProvider", err)
	}
	if adapter.calls != 0 {
		t.Fatalf("disabled invite-only provider invoked adapter %d times", adapter.calls)
	}
}

// TestServiceProvenUnknownIdentityRestoresUsernamePromptOnly: after the proof,
// an identity without an account asks for a local username by restoring the
// flow with only the prompt added.
func TestServiceProvenUnknownIdentityRestoresUsernamePromptOnly(t *testing.T) {
	service, adapter, resolver, store := newServiceHarness(t)
	adapter.advance = func(_ json.RawMessage, input ActionInput) (AdvanceResult, error) {
		if input.Kind == ActionRedirect {
			return AdvanceResult{
				State: json.RawMessage(`{"proof":"private"}`),
				Next:  &NextAction{Kind: ActionPublishProof, Public: map[string]any{"challenge": "public"}},
			}, nil
		}
		return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "iss", Subject: "sub"}}, nil
	}
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	baseRequest := AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
		ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect},
	}
	view, err := service.PrepareFlow(context.Background(), baseRequest)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := view.Action.Public["requiresLocalUsername"]; exists {
		t.Fatalf("prepare prompted for a username before the proof: %+v", view.Action)
	}
	key := FlowKey(begin.FlowID)
	before, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	beforeState, err := DecodeFlowState(before)
	if err != nil {
		t.Fatal(err)
	}

	resolver.err = ErrLocalUsernameRequired
	baseRequest.Input.Kind = ActionPublishProof
	if _, err := service.VerifyFlow(context.Background(), baseRequest); !errors.Is(err, ErrLocalUsernameRequired) {
		t.Fatalf("error = %v, want local username required", err)
	}
	if len(resolver.resolveContexts) != 1 || !resolver.resolveContexts[0].RequireLocalUsername {
		t.Fatalf("resolver context did not preserve prepared local-username contract: %+v", resolver.resolveContexts)
	}
	after, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	afterState, err := DecodeFlowState(after)
	if err != nil {
		t.Fatal(err)
	}
	if string(beforeState.AdapterState) != string(afterState.AdapterState) ||
		beforeState.ProviderID != afterState.ProviderID ||
		beforeState.ProviderSlug != afterState.ProviderSlug ||
		beforeState.Protocol != afterState.Protocol ||
		beforeState.Intent != afterState.Intent ||
		beforeState.ReturnTo != afterState.ReturnTo ||
		beforeState.BrowserDigest != afterState.BrowserDigest ||
		!beforeState.ExpiresAt.Equal(afterState.ExpiresAt) ||
		beforeState.CurrentAction.Kind != afterState.CurrentAction.Kind ||
		beforeState.CurrentAction.Public["challenge"] != afterState.CurrentAction.Public["challenge"] ||
		afterState.CurrentAction.Public["requiresLocalUsername"] != true {
		t.Fatalf("restored state changed beyond username prompt:\nbefore=%+v\nafter=%+v", beforeState, afterState)
	}
}

func TestServiceCompletionRefreshesAvatar(t *testing.T) {
	tests := []struct {
		name    string
		begin   func(*Service) (*BeginResult, error)
		request func(*BeginResult) AdvanceRequest
	}{
		{
			name: "login",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginPublic(context.Background(), "corp", "/", false)
			},
			request: func(begin *BeginResult) AdvanceRequest {
				return AdvanceRequest{
					FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
					ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic,
					Input: ActionInput{Kind: ActionRedirect},
				}
			},
		},
		{
			name: "link",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginLink(context.Background(), "corp", "/identities", 9, "session-1")
			},
			request: func(begin *BeginResult) AdvanceRequest {
				return AdvanceRequest{
					FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
					ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRouteLink,
					AccountID: new(int32(9)), SessionID: "session-1",
					Input: ActionInput{Kind: ActionRedirect},
				}
			},
		},
		{
			name: "invite",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginInvite(context.Background(), "invite-token", "", "/")
			},
			request: func(begin *BeginResult) AdvanceRequest {
				return AdvanceRequest{
					FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
					ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic,
					Input: ActionInput{Kind: ActionRedirect},
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, adapter, resolver, _ := newServiceHarness(t)
			resolver.outcome.AccountID = 9
			avatars := &serviceFakeAvatar{}
			service.SetAvatarManager(avatars)
			adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
				return AdvanceResult{Identity: &VerifiedIdentity{
					Issuer: "iss", Subject: "sub", AvatarURL: "https://cdn.test/avatar.png",
				}}, nil
			}
			begin, err := test.begin(service)
			if err != nil {
				t.Fatal(err)
			}
			completion, err := service.VerifyFlow(context.Background(), test.request(begin))
			if err != nil {
				t.Fatal(err)
			}
			if avatars.calls != 1 || len(avatars.accounts) != 1 || avatars.accounts[0] != completion.AccountID {
				t.Fatalf("avatar refreshes = %d for accounts %v, want one for account %d", avatars.calls, avatars.accounts, completion.AccountID)
			}
			if avatars.delivery.URL != "https://cdn.test/avatar.png" {
				t.Fatalf("avatar delivery = %+v, want the verified identity's URL", avatars.delivery)
			}
		})
	}
}

func TestServiceAuditsBrowserAndProviderFailures(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*Service, *BeginResult)
		browser    func(*BeginResult) string
		wantReason FailureReason
	}{
		{
			name:       "browser binding",
			mutate:     func(*Service, *BeginResult) {},
			browser:    func(*BeginResult) string { return "wrong-browser" },
			wantReason: FailureBrowserBindingMismatch,
		},
		{
			name: "provider disabled after begin",
			mutate: func(service *Service, _ *BeginResult) {
				service.providers = fakeProviderLoader{provider: Provider{
					ID: 7, Slug: "corp", Protocol: "fake", Mode: ModeAutoProvision, Disabled: true,
				}}
			},
			browser:    func(begin *BeginResult) string { return begin.BrowserToken },
			wantReason: FailureProviderUnavailable,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, _, _, _ := newServiceHarness(t)
			writer := &serviceRecordingAudit{}
			service.audit = writer
			begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
			if err != nil {
				t.Fatal(err)
			}
			test.mutate(service, begin)

			_, err = service.VerifyFlow(context.Background(), AdvanceRequest{
				FlowID: begin.FlowID, BrowserToken: test.browser(begin),
				ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect},
			})
			if ae := authn.AsAuthError(err); ae == nil || ae.Code != "federation_state_invalid" {
				t.Fatalf("public error = %v, want federation_state_invalid", err)
			}
			if len(writer.records) != 1 || writer.records[0].Detail["reason"] != string(test.wantReason) {
				t.Fatalf("audit records = %+v, want reason %q", writer.records, test.wantReason)
			}
			if writer.records[0].AccountID != nil {
				t.Fatalf("login failure attached account: %+v", writer.records[0])
			}
		})
	}
}

func TestServiceAuditsAllowlistedAdapterFailuresForEveryIntent(t *testing.T) {
	tests := []struct {
		name          string
		begin         func(*Service) (*BeginResult, error)
		request       func(*BeginResult) AdvanceRequest
		wantAccountID *int32
	}{
		{
			name: "login",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginPublic(context.Background(), "corp", "/", false)
			},
			request: func(begin *BeginResult) AdvanceRequest {
				return AdvanceRequest{FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect}}
			},
		},
		{
			name: "invite",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginInvite(context.Background(), "invite-token", "", "/")
			},
			request: func(begin *BeginResult) AdvanceRequest {
				return AdvanceRequest{FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect}}
			},
		},
		{
			name: "link",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginLink(context.Background(), "corp", "/", 9, "session-1")
			},
			request: func(begin *BeginResult) AdvanceRequest {
				return AdvanceRequest{
					FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRouteLink,
					AccountID: new(int32(9)), SessionID: "session-1", Input: ActionInput{Kind: ActionRedirect},
				}
			},
			wantAccountID: new(int32(9)),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, adapter, _, _ := newServiceHarness(t)
			writer := &serviceRecordingAudit{}
			service.audit = writer
			adapter.advance = func(json.RawMessage, ActionInput) (AdvanceResult, error) {
				return AdvanceResult{}, NewFailure(FailureTokenEndpointDrift, map[string]any{
					"expected": "https://issuer.test/token",
					"got":      "https://other.test/token",
					"secret":   "must-not-be-audited",
				})
			}
			begin, err := test.begin(service)
			if err != nil {
				t.Fatal(err)
			}

			_, err = service.VerifyFlow(context.Background(), test.request(begin))
			if ae := authn.AsAuthError(err); ae == nil || ae.Code != "federation_state_invalid" {
				t.Fatalf("public error = %v, want federation_state_invalid", err)
			}
			if len(writer.records) != 1 {
				t.Fatalf("audit records = %+v", writer.records)
			}
			record := writer.records[0]
			if record.Detail["reason"] != string(FailureTokenEndpointDrift) ||
				record.Detail["idp_slug"] != "corp" ||
				record.Detail["expected"] != "https://issuer.test/token" ||
				record.Detail["got"] != "https://other.test/token" {
				t.Fatalf("audit detail = %+v", record.Detail)
			}
			if _, leaked := record.Detail["secret"]; leaked {
				t.Fatalf("audit detail leaked non-allowlisted field: %+v", record.Detail)
			}
			if test.wantAccountID == nil && record.AccountID != nil ||
				test.wantAccountID != nil && (record.AccountID == nil || *record.AccountID != *test.wantAccountID) {
				t.Fatalf("audit account = %v, want %v", record.AccountID, test.wantAccountID)
			}
		})
	}
}

func TestServiceAuditsInviteStartFailureWithoutLeakingDetails(t *testing.T) {
	service, adapter, _, _ := newServiceHarness(t)
	service.providers = fakeProviderLoader{inviteErr: NewFailure(FailureInviteExpired, map[string]any{
		"token": "must-not-be-audited",
	})}
	writer := &serviceRecordingAudit{}
	service.audit = writer

	_, err := service.BeginInvite(context.Background(), "secret-invite", "", "/")
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "invite_required" {
		t.Fatalf("public error = %v, want invite_required", err)
	}
	if adapter.calls != 0 {
		t.Fatalf("invalid invite invoked adapter %d times", adapter.calls)
	}
	if len(writer.records) != 1 || writer.records[0].Detail["reason"] != string(FailureInviteExpired) {
		t.Fatalf("audit records = %+v", writer.records)
	}
	if _, leaked := writer.records[0].Detail["token"]; leaked {
		t.Fatalf("audit leaked invite token: %+v", writer.records[0].Detail)
	}
}

func TestServiceAuditsLinkResolverFailureClassification(t *testing.T) {
	service, adapter, resolver, _ := newServiceHarness(t)
	writer := &serviceRecordingAudit{}
	service.audit = writer
	adapter.advance = func(json.RawMessage, ActionInput) (AdvanceResult, error) {
		return AdvanceResult{Identity: &VerifiedIdentity{
			Issuer: "https://issuer.test", Subject: "sub", EmailVerificationSupported: true,
		}}, nil
	}
	resolver.err = NewFailure(FailureEmailNotVerified, map[string]any{
		"upstream_iss": "https://issuer.test",
		"email":        "must-not-be-audited@example.test",
	})
	begin, err := service.BeginLink(context.Background(), "corp", "/", 9, "session-1")
	if err != nil {
		t.Fatal(err)
	}

	_, err = service.VerifyFlow(context.Background(), AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRouteLink,
		AccountID: new(int32(9)), SessionID: "session-1", Input: ActionInput{Kind: ActionRedirect},
	})
	if ae := authn.AsAuthError(err); ae == nil || ae.Code != "email_not_verified" {
		t.Fatalf("public error = %v, want email_not_verified", err)
	}
	if len(writer.records) != 1 {
		t.Fatalf("audit records = %+v", writer.records)
	}
	record := writer.records[0]
	if record.AccountID == nil || *record.AccountID != 9 ||
		record.Detail["reason"] != string(FailureEmailNotVerified) ||
		record.Detail["upstream_iss"] != "https://issuer.test" {
		t.Fatalf("audit record = %+v", record)
	}
	if _, leaked := record.Detail["email"]; leaked {
		t.Fatalf("audit leaked email: %+v", record.Detail)
	}
}

func TestServiceEnforcesCallbackRouteIntent(t *testing.T) {
	tests := []struct {
		name          string
		begin         func(*Service) (*BeginResult, error)
		route         CallbackRoute
		accountID     *int32
		sessionID     string
		wantAccountID *int32
	}{
		{
			name: "login state on link route",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginPublic(context.Background(), "corp", "/", false)
			},
			route: CallbackRouteLink, accountID: new(int32(9)), sessionID: "session-1",
			wantAccountID: new(int32(9)),
		},
		{
			name: "invite state on link route",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginInvite(context.Background(), "invite-token", "", "/")
			},
			route: CallbackRouteLink, accountID: new(int32(9)), sessionID: "session-1",
			wantAccountID: new(int32(9)),
		},
		{
			name: "link state on public route",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginLink(context.Background(), "corp", "/", 9, "session-1")
			},
			route: CallbackRoutePublic,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, adapter, resolver, _ := newServiceHarness(t)
			writer := &serviceRecordingAudit{}
			service.audit = writer
			begin, err := test.begin(service)
			if err != nil {
				t.Fatal(err)
			}
			beginCalls := adapter.calls

			_, err = service.VerifyFlow(context.Background(), AdvanceRequest{
				FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
				ProviderSlug: "corp", Protocol: "fake", CallbackRoute: test.route,
				AccountID: test.accountID, SessionID: test.sessionID,
				Input: ActionInput{Kind: ActionRedirect},
			})
			if ae := authn.AsAuthError(err); ae == nil || ae.Code != "federation_state_invalid" {
				t.Fatalf("public error = %v, want federation_state_invalid", err)
			}
			if adapter.calls != beginCalls || resolver.calls != 0 {
				t.Fatalf("route mismatch reached adapter/resolver: adapter=%d resolver=%d", adapter.calls, resolver.calls)
			}
			if len(writer.records) != 1 || writer.records[0].Detail["reason"] != string(FailureStateInvalid) {
				t.Fatalf("audit records = %+v", writer.records)
			}
			record := writer.records[0]
			if test.wantAccountID == nil && record.AccountID != nil ||
				test.wantAccountID != nil && (record.AccountID == nil || *record.AccountID != *test.wantAccountID) {
				t.Fatalf("audit account = %v, want %v", record.AccountID, test.wantAccountID)
			}
		})
	}
}

func TestIntentInviteIsAcceptedOnlyOnLocalAndPublicCallbackRoutes(t *testing.T) {
	if !callbackRouteAllowsIntent(CallbackRouteLocal, IntentInvite) {
		t.Fatal("local callback route rejected IntentInvite")
	}
	if !callbackRouteAllowsIntent(CallbackRoutePublic, IntentInvite) {
		t.Fatal("public callback route rejected IntentInvite")
	}
	if callbackRouteAllowsIntent(CallbackRouteLink, IntentInvite) {
		t.Fatal("link callback route accepted IntentInvite")
	}
}

func TestServicePublicCallbackAcceptsLoginAndInvite(t *testing.T) {
	tests := []struct {
		name  string
		begin func(*Service) (*BeginResult, error)
	}{
		{
			name: "login",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginPublic(context.Background(), "corp", "/", false)
			},
		},
		{
			name: "invite",
			begin: func(service *Service) (*BeginResult, error) {
				return service.BeginInvite(context.Background(), "invite-token", "", "/")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, adapter, _, _ := newServiceHarness(t)
			adapter.advance = func(json.RawMessage, ActionInput) (AdvanceResult, error) {
				return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "iss", Subject: "sub"}}, nil
			}
			begin, err := test.begin(service)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.VerifyFlow(context.Background(), AdvanceRequest{
				FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
				ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic,
				Input: ActionInput{Kind: ActionRedirect},
			}); err != nil {
				t.Fatalf("public callback rejected %s state: %v", test.name, err)
			}
		})
	}
}

func TestServiceAttributesInvalidLinkStateToRequestAccount(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*Service, kv.Store) AdvanceRequest
	}{
		{
			name: "missing",
			setup: func(_ *Service, _ kv.Store) AdvanceRequest {
				return AdvanceRequest{FlowID: "missing-flow"}
			},
		},
		{
			name: "malformed",
			setup: func(_ *Service, store kv.Store) AdvanceRequest {
				if err := store.SetEx(context.Background(), FlowKey("malformed-flow"), "database-secret", time.Minute); err != nil {
					t.Fatal(err)
				}
				return AdvanceRequest{FlowID: "malformed-flow"}
			},
		},
		{
			name: "replayed",
			setup: func(service *Service, _ kv.Store) AdvanceRequest {
				begin, err := service.BeginLink(context.Background(), "corp", "/", 9, "session-1")
				if err != nil {
					t.Fatal(err)
				}
				request := AdvanceRequest{
					FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, ProviderSlug: "corp", Protocol: "fake",
					CallbackRoute: CallbackRouteLink, AccountID: new(int32(9)), SessionID: "session-1",
					Input: ActionInput{Kind: ActionRedirect},
				}
				if _, err := service.VerifyFlow(context.Background(), request); err != nil {
					t.Fatal(err)
				}
				return request
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, adapter, _, store := newServiceHarness(t)
			adapter.advance = func(json.RawMessage, ActionInput) (AdvanceResult, error) {
				return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "iss", Subject: "sub"}}, nil
			}
			request := test.setup(service, store)
			request.CallbackRoute = CallbackRouteLink
			request.AccountID = new(int32(9))
			request.SessionID = "session-1"
			request.Input.Kind = ActionRedirect
			writer := &serviceRecordingAudit{}
			service.audit = writer

			_, err := service.VerifyFlow(context.Background(), request)
			if ae := authn.AsAuthError(err); ae == nil || ae.Code != "federation_state_invalid" {
				t.Fatalf("public error = %v, want federation_state_invalid", err)
			}
			if len(writer.records) != 1 {
				t.Fatalf("audit records = %+v", writer.records)
			}
			record := writer.records[0]
			if record.AccountID == nil || *record.AccountID != 9 ||
				record.Detail["reason"] != string(FailureStateInvalid) {
				t.Fatalf("audit record = %+v", record)
			}
			if len(record.Detail) != 1 {
				t.Fatalf("invalid state audit leaked detail: %+v", record.Detail)
			}
		})
	}
}

func TestServiceRejectsInvalidOrMissingFlowBeforeLeaseWrite(t *testing.T) {
	const (
		missingCanonicalFlowID = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		oversizedFlowID        = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	)
	for _, flowID := range []string{missingCanonicalFlowID, oversizedFlowID} {
		t.Run(flowID, func(t *testing.T) {
			service, _, _, baseStore := newServiceHarness(t)
			store := &setNXRecordingStore{Store: baseStore}
			service.kv = store
			request := AdvanceRequest{
				FlowID: flowID, CallbackRoute: CallbackRoutePublic,
				ProviderSlug: "corp", Protocol: "fake", Input: ActionInput{Kind: ActionRedirect},
			}

			if _, err := service.PrepareFlow(context.Background(), request); err == nil {
				t.Fatal("PrepareFlow accepted invalid or missing flow")
			}
			if _, err := service.VerifyFlow(context.Background(), request); err == nil {
				t.Fatal("VerifyFlow accepted invalid or missing flow")
			}
			if len(store.keys) != 0 {
				t.Fatalf("lease writes = %v, want none", store.keys)
			}
		})
	}
}

func TestServiceLeaseReleaseCannotDeleteNewOwner(t *testing.T) {
	const flowID = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	service, _, _, store := newServiceHarness(t)
	oldLease, err := service.lock(context.Background(), flowID)
	if err != nil {
		t.Fatal(err)
	}
	lockKey := FlowLockKey(flowID)
	oldOwner, err := store.Get(context.Background(), lockKey)
	if err != nil {
		t.Fatal(err)
	}
	if oldOwner == "" || oldOwner == "1" {
		t.Fatalf("lease owner = %q, want unique owner token", oldOwner)
	}
	if err := store.Del(context.Background(), lockKey); err != nil {
		t.Fatal(err)
	}
	locked, err := store.SetNX(context.Background(), lockKey, "new-owner", time.Minute)
	if err != nil || !locked {
		t.Fatalf("replacement lease = (%v, %v), want acquired", locked, err)
	}

	oldLease.release()

	if got, err := store.Get(context.Background(), lockKey); err != nil || got != "new-owner" {
		t.Fatalf("replacement lease after stale release = (%q, %v), want new-owner", got, err)
	}
}

func TestServiceRenewsLeaseDuringLongAdapterOperation(t *testing.T) {
	service, adapter, _, store := newServiceHarness(t)
	service.config.LockTTL = 30 * time.Millisecond
	entered := make(chan struct{})
	proceed := make(chan struct{})
	adapter.advanceContext = func(ctx context.Context, _ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
		close(entered)
		select {
		case <-proceed:
			return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "iss", Subject: "sub"}}, nil
		case <-ctx.Done():
			return AdvanceResult{}, ctx.Err()
		}
	}
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, verifyErr := service.VerifyFlow(context.Background(), AdvanceRequest{
			FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
			ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic,
			Input: ActionInput{Kind: ActionRedirect},
		})
		result <- verifyErr
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("adapter did not start")
	}
	time.Sleep(75 * time.Millisecond)
	competing, competingErr := store.SetNX(context.Background(), FlowLockKey(begin.FlowID), "competing-owner", time.Minute)
	close(proceed)
	select {
	case verifyErr := <-result:
		if verifyErr != nil {
			t.Fatalf("VerifyFlow after long operation: %v", verifyErr)
		}
	case <-time.After(time.Second):
		t.Fatal("VerifyFlow did not stop")
	}
	if competingErr != nil {
		t.Fatal(competingErr)
	}
	if competing {
		t.Fatal("lease expired while adapter operation was active")
	}
	if _, err := store.Get(context.Background(), FlowLockKey(begin.FlowID)); !errors.Is(err, kv.ErrKeyNotFound) {
		t.Fatalf("lease survived operation: %v", err)
	}
}

func TestServiceCancellationKeepsLeaseUntilBlockedNonTerminalAdapterReturns(t *testing.T) {
	service, adapter, _, baseStore := newServiceHarness(t)
	store := &contextRespectingStore{Store: baseStore}
	service.kv = store
	service.config.LockTTL = 30 * time.Millisecond
	entered := make(chan struct{})
	canceled := make(chan struct{})
	unblock := make(chan struct{})
	adapter.advanceContext = func(ctx context.Context, _ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-unblock
		return AdvanceResult{}, ctx.Err()
	}
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	requestCtx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, prepareErr := service.PrepareFlow(requestCtx, AdvanceRequest{
			FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
			ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic,
			Input: ActionInput{Kind: ActionRedirect},
		})
		result <- prepareErr
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("adapter did not start")
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("adapter operation context was not canceled")
	}

	time.Sleep(75 * time.Millisecond)
	competing, err := store.SetNX(context.Background(), FlowLockKey(begin.FlowID), "competing-owner", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if competing {
		t.Fatal("lease expired while canceled adapter operation was still unwinding")
	}

	close(unblock)
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("PrepareFlow error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("PrepareFlow did not return")
	}
	if _, err := store.Get(context.Background(), FlowLockKey(begin.FlowID)); !errors.Is(err, kv.ErrKeyNotFound) {
		t.Fatalf("lease survived release: %v", err)
	}
}

func TestServiceLocalStepCancellationRestoresFlowWithDetachedContext(t *testing.T) {
	service, adapter, _, baseStore := newServiceHarness(t)
	store := &contextRespectingStore{Store: baseStore}
	service.kv = store
	entered := make(chan struct{})
	adapter.advanceContext = func(ctx context.Context, _ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
		close(entered)
		<-ctx.Done()
		return AdvanceResult{}, ctx.Err()
	}
	adapter.beginAction = NextAction{Kind: ActionPublishProof, Public: map[string]any{"proof": "abc"}}
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	key := FlowKey(begin.FlowID)
	before, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	requestCtx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, verifyErr := service.VerifyFlow(requestCtx, AdvanceRequest{
			FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
			ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic,
			Input: ActionInput{Kind: ActionPublishProof},
		})
		result <- verifyErr
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("adapter did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("VerifyFlow error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("VerifyFlow did not return")
	}
	after, err := store.Get(context.Background(), key)
	if err != nil {
		t.Fatalf("canceled terminal flow was not restored: %v", err)
	}
	if after != before {
		t.Fatal("canceled terminal restoration changed flow state")
	}
	if _, err := store.Get(context.Background(), FlowLockKey(begin.FlowID)); !errors.Is(err, kv.ErrKeyNotFound) {
		t.Fatalf("lease survived release: %v", err)
	}
}

func TestServiceLeaseLossCancelsAdapterOperationContext(t *testing.T) {
	service, adapter, _, baseStore := newServiceHarness(t)
	store := &leaseLossStore{
		Store:           baseStore,
		renewalAttempts: make(chan struct{}, 1),
	}
	service.kv = store
	service.config.LockTTL = 30 * time.Millisecond
	entered := make(chan struct{})
	canceled := make(chan struct{})
	adapter.advanceContext = func(ctx context.Context, _ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
		close(entered)
		<-ctx.Done()
		close(canceled)
		return AdvanceResult{}, ctx.Err()
	}
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	store.leaseKey = FlowLockKey(begin.FlowID)
	result := make(chan error, 1)
	go func() {
		_, prepareErr := service.PrepareFlow(context.Background(), AdvanceRequest{
			FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
			ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic,
			Input: ActionInput{Kind: ActionRedirect},
		})
		result <- prepareErr
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("adapter did not start")
	}
	select {
	case <-store.renewalAttempts:
	case <-time.After(time.Second):
		t.Fatal("lease renewal was not attempted")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("lease loss did not cancel adapter operation context")
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrKVUnavailable) {
			t.Fatalf("PrepareFlow error = %v, want ErrKVUnavailable", err)
		}
	case <-time.After(time.Second):
		t.Fatal("PrepareFlow did not return after lease loss")
	}
	if _, err := baseStore.Get(context.Background(), FlowLockKey(begin.FlowID)); !errors.Is(err, kv.ErrKeyNotFound) {
		t.Fatalf("lease survived release: %v", err)
	}
}
func TestServiceRedirectFlowFailureAuditedAndConsumed(t *testing.T) {
	for _, protocol := range []string{"oidc", "steam"} {
		t.Run(protocol, func(t *testing.T) {
			registry := NewRegistry()
			if err := registry.RegisterDefinition(fakeDefinition{protocol: protocol, descriptor: descriptor(protocol)}); err != nil {
				t.Fatal(err)
			}
			adapter := &serviceFakeAdapter{
				protocol:    protocol,
				beginState:  json.RawMessage(`{"step":"redirect"}`),
				beginAction: NextAction{Kind: ActionRedirect, URL: "https://upstream.test"},
				advance: func(json.RawMessage, ActionInput) (AdvanceResult, error) {
					return AdvanceResult{}, NewFailure(FailureCodeExchange, nil)
				},
			}
			if err := registry.RegisterAdapter(adapter); err != nil {
				t.Fatal(err)
			}
			writer := &serviceRecordingAudit{}
			baseStore := kv.NewMemoryStore()
			provider := Provider{ID: 7, Slug: "corp", Protocol: protocol, Mode: ModeAutoProvision, AllowSignIn: true}
			service := NewService(registry, fakeProviderLoader{provider: provider}, baseStore, &serviceFakeResolver{}, ServiceConfig{StateTTL: time.Minute, PublicOrigin: "https://idp.test", Audit: writer})
			begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
			if err != nil {
				t.Fatal(err)
			}
			service.kv = &failingRestoreStore{Store: baseStore, failSetEx: true}
			_, err = service.VerifyFlow(context.Background(), AdvanceRequest{
				FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
				ProviderSlug: "corp", Protocol: protocol, CallbackRoute: CallbackRoutePublic,
				Input: ActionInput{Kind: ActionRedirect},
			})
			// The store refuses writes: a restore attempt would surface
			// as kv unavailable instead of the flow's own failure.
			if err == nil || errors.Is(err, ErrKVUnavailable) {
				t.Fatalf("VerifyFlow error = %v", err)
			}
			if _, err := baseStore.Get(context.Background(), FlowKey(begin.FlowID)); !errors.Is(err, kv.ErrKeyNotFound) {
				t.Fatalf("redirect flow survived a failed verify: %v", err)
			}
			if len(writer.records) != 1 || writer.records[0].Event != audit.EventFail ||
				writer.records[0].Detail["reason"] != string(FailureCodeExchange) {
				t.Fatalf("audit records = %#v", writer.records)
			}
		})
	}
}

func TestServiceConcurrentVerifyCallsAdapterOnceAndDoesNotResurrectFlow(t *testing.T) {
	service, adapter, _, store := newServiceHarness(t)
	entered := make(chan struct{})
	proceed := make(chan struct{})
	adapter.advanceContext = func(context.Context, json.RawMessage, ActionInput) (AdvanceResult, error) {
		close(entered)
		<-proceed
		return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "iss", Subject: "sub"}}, nil
	}
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	beforeAdvanceCalls := adapter.calls
	type verifyResult struct {
		completion *CompletionResult
		err        error
	}
	winner := make(chan verifyResult, 1)
	request := AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
		ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic,
		Input: ActionInput{Kind: ActionRedirect},
	}
	go func() {
		completion, verifyErr := service.VerifyFlow(context.Background(), request)
		winner <- verifyResult{completion: completion, err: verifyErr}
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first verify did not enter adapter")
	}
	loserCompletion, loserErr := service.VerifyFlow(context.Background(), request)
	if loserCompletion != nil {
		t.Fatalf("loser completion = %+v", loserCompletion)
	}
	var authErr *authn.AuthError
	if !errors.As(loserErr, &authErr) || authErr.Code != "federation_state_invalid" {
		t.Fatalf("loser error = %v", loserErr)
	}
	close(proceed)
	result := <-winner
	if result.err != nil || result.completion == nil {
		t.Fatalf("winner = (%+v, %v)", result.completion, result.err)
	}
	if got := adapter.calls - beforeAdvanceCalls; got != 1 {
		t.Fatalf("Adapter.Advance calls = %d", got)
	}
	if _, err := store.Get(context.Background(), FlowKey(begin.FlowID)); !errors.Is(err, kv.ErrKeyNotFound) {
		t.Fatalf("flow resurrected after concurrent verify: %v", err)
	}
}

func TestServiceStaleVerifyFenceCannotResurrectOrOverwrite(t *testing.T) {
	for _, test := range []struct {
		name      string
		newerFlow string
	}{
		{name: "terminal commit"},
		{name: "newer prepared state", newerFlow: `{"newer":"prepared"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, adapter, _, baseStore := newServiceHarness(t)
			begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
			if err != nil {
				t.Fatal(err)
			}
			gate := &fencedDeleteGateStore{Store: baseStore, entered: make(chan struct{}), proceed: make(chan struct{})}
			service.kv = gate
			result := make(chan error, 1)
			go func() {
				_, verifyErr := service.VerifyFlow(context.Background(), AdvanceRequest{
					FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
					ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic,
					Input: ActionInput{Kind: ActionRedirect},
				})
				result <- verifyErr
			}()
			select {
			case <-gate.entered:
			case <-time.After(time.Second):
				t.Fatal("verify did not reach fenced consume")
			}
			lockKey, flowKey := FlowLockKey(begin.FlowID), FlowKey(begin.FlowID)
			if err := baseStore.Del(context.Background(), lockKey); err != nil {
				t.Fatal(err)
			}
			if ok, err := baseStore.SetNX(context.Background(), lockKey, "new-owner", time.Minute); err != nil || !ok {
				t.Fatalf("new owner lease = (%v, %v)", ok, err)
			}
			if test.newerFlow == "" {
				if err := baseStore.Del(context.Background(), flowKey); err != nil {
					t.Fatal(err)
				}
			} else if err := baseStore.SetEx(context.Background(), flowKey, test.newerFlow, time.Minute); err != nil {
				t.Fatal(err)
			}
			close(gate.proceed)
			if err := <-result; err == nil {
				t.Fatal("stale verify unexpectedly succeeded")
			}
			if adapter.calls != 1 {
				t.Fatalf("adapter calls = %d, stale worker reached adapter", adapter.calls)
			}
			if test.newerFlow == "" {
				if _, err := baseStore.Get(context.Background(), flowKey); !errors.Is(err, kv.ErrKeyNotFound) {
					t.Fatalf("terminal flow resurrected: %v", err)
				}
			} else if got, err := baseStore.Get(context.Background(), flowKey); err != nil || got != test.newerFlow {
				t.Fatalf("newer flow = (%q, %v)", got, err)
			}
		})
	}
}

func TestServiceFencedConsumeBackendFailureDoesNotReinsert(t *testing.T) {
	service, adapter, _, baseStore := newServiceHarness(t)
	begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	before, err := baseStore.Get(context.Background(), FlowKey(begin.FlowID))
	if err != nil {
		t.Fatal(err)
	}
	gate := &fencedDeleteGateStore{Store: baseStore, entered: make(chan struct{}), proceed: make(chan struct{}), err: errors.New("backend failed")}
	close(gate.proceed)
	service.kv = gate
	_, err = service.VerifyFlow(context.Background(), AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
		ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic,
		Input: ActionInput{Kind: ActionRedirect},
	})
	if !errors.Is(err, ErrKVUnavailable) {
		t.Fatalf("VerifyFlow error = %v", err)
	}
	if gate.setEx != 0 {
		t.Fatalf("stale flow reinsert attempts = %d", gate.setEx)
	}
	if got, err := baseStore.Get(context.Background(), FlowKey(begin.FlowID)); err != nil || got != before {
		t.Fatalf("original flow = (%q, %v)", got, err)
	}
	if adapter.calls != 1 {
		t.Fatalf("adapter calls = %d", adapter.calls)
	}
}

type namedServiceDefinition struct {
	protocol string
	ready    bool
}

func (d namedServiceDefinition) Protocol() string                           { return d.protocol }
func (d namedServiceDefinition) Descriptor() Descriptor                     { return descriptor(d.protocol) }
func (namedServiceDefinition) ValidateConfig(json.RawMessage) error         { return nil }
func (namedServiceDefinition) ValidateSecret(json.RawMessage, []byte) error { return nil }
func (d namedServiceDefinition) Ready(Provider) bool                        { return d.ready }
func (namedServiceDefinition) RelaysFragment(Provider) bool                 { return false }

// newNamedServiceHarness builds a service over one enabled provider named
// "Corporate SSO". The loader is returned by pointer so a test can disable or
// remove the provider after a flow has begun.
func newNamedServiceHarness(t *testing.T, protocol string, ready bool) (*Service, *serviceFakeAdapter, *serviceFakeResolver, *fakeProviderLoader) {
	t.Helper()
	registry := NewRegistry()
	if err := registry.RegisterDefinition(namedServiceDefinition{protocol: protocol, ready: ready}); err != nil {
		t.Fatal(err)
	}
	action := NextAction{Kind: ActionRedirect, URL: "https://upstream.test"}
	mode := ModeAutoProvision
	if protocol == "vrchat" {
		action = NextAction{Kind: ActionCollectIdentity}
		mode = ModeLinkOnly
	}
	adapter := &serviceFakeAdapter{protocol: protocol, beginState: json.RawMessage(`{"step":1}`), beginAction: action}
	if err := registry.RegisterAdapter(adapter); err != nil {
		t.Fatal(err)
	}
	resolver := &serviceFakeResolver{outcome: ResolveOutcome{AccountID: 5, IdentityID: 8, ProviderID: 7, AMR: []string{"fake"}, Confirmed: true}}
	loader := &fakeProviderLoader{provider: Provider{ID: 7, Slug: "corp", DisplayName: "Corporate SSO", Protocol: protocol, Mode: mode, AllowSignIn: true}}
	service := NewService(registry, loader, kv.NewMemoryStore(), resolver, ServiceConfig{StateTTL: time.Minute, PublicOrigin: "https://idp.test"})
	return service, adapter, resolver, loader
}

func TestEnabledProviderName(t *testing.T) {
	service, _, _, loader := newNamedServiceHarness(t, "fake", true)
	if got := service.EnabledProviderName(context.Background(), "corp"); got != "Corporate SSO" {
		t.Fatalf("enabled provider name = %q", got)
	}
	if got := service.EnabledProviderName(context.Background(), ""); got != "" {
		t.Fatalf("empty slug name = %q", got)
	}
	loader.provider.Disabled = true
	if got := service.EnabledProviderName(context.Background(), "corp"); got != "" {
		t.Fatalf("disabled provider name = %q", got)
	}
	loader.provider.Disabled = false
	loader.bySlugErr = ErrUnknownProvider
	if got := service.EnabledProviderName(context.Background(), "corp"); got != "" {
		t.Fatalf("unknown provider name = %q", got)
	}
}

func TestServiceResolverErrorsCarryProviderName(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code string
	}{
		{"invite required", authn.ErrInviteRequired(), "invite_required"},
		{"email not verified", authn.ErrEmailNotVerified(), "email_not_verified"},
		{"link required", authn.ErrLinkRequired(), "link_required"},
		{"email not verified failure", NewFailure(FailureEmailNotVerified, map[string]any{"upstream_iss": "iss"}), "email_not_verified"},
		{"domain not allowed failure", NewFailure(FailureDomainNotAllowed, nil), "invite_required"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service, adapter, resolver, _ := newNamedServiceHarness(t, "fake", true)
			adapter.advance = func(json.RawMessage, ActionInput) (AdvanceResult, error) {
				return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "iss", Subject: "sub"}}, nil
			}
			resolver.err = test.err
			begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.VerifyFlow(context.Background(), AdvanceRequest{
				FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
				ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect},
			})
			public := authn.AsAuthError(err)
			if public == nil || public.Code != test.code || public.Details["federationName"] != "Corporate SSO" {
				t.Fatalf("error = %#v", public)
			}
		})
	}

	t.Run("resolver name is kept", func(t *testing.T) {
		service, adapter, resolver, _ := newNamedServiceHarness(t, "fake", true)
		adapter.advance = func(json.RawMessage, ActionInput) (AdvanceResult, error) {
			return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "iss", Subject: "sub"}}, nil
		}
		resolver.err = authn.ErrFederationIdentityConflict("resolver", "Resolver Name")
		begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
		if err != nil {
			t.Fatal(err)
		}
		_, err = service.VerifyFlow(context.Background(), AdvanceRequest{
			FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
			ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect},
		})
		if public := authn.AsAuthError(err); public == nil || public.Details["federationName"] != "Resolver Name" {
			t.Fatalf("error = %#v", public)
		}
	})
}

func TestServiceVRChatUpstreamRateLimitCarriesProviderName(t *testing.T) {
	service, adapter, _, _ := newNamedServiceHarness(t, "vrchat", true)
	adapter.advance = func(json.RawMessage, ActionInput) (AdvanceResult, error) {
		return AdvanceResult{}, NewRateLimitedFailure(5 * time.Second)
	}
	begin, err := service.BeginLink(context.Background(), "corp", "/security", 5, "session")
	if err != nil {
		t.Fatal(err)
	}
	request := AdvanceRequest{
		FlowID: begin.FlowID, BrowserToken: begin.BrowserToken, CallbackRoute: CallbackRouteLocal,
		AccountID: new(int32(5)), SessionID: "session", Input: ActionInput{Kind: ActionCollectIdentity},
	}
	_, prepareErr := service.PrepareFlow(context.Background(), request)
	_, verifyErr := service.VerifyFlow(context.Background(), request)
	for step, err := range map[string]error{"prepare": prepareErr, "verify": verifyErr} {
		public := authn.AsAuthError(err)
		if public == nil || public.Code != "upstream_rate_limited" || public.RetryAfter != 5*time.Second ||
			public.Details["federationName"] != "Corporate SSO" {
			t.Fatalf("%s error = %#v", step, public)
		}
	}
}

func TestServiceVRChatNotReadyBeginCarriesProviderName(t *testing.T) {
	service, _, _, _ := newNamedServiceHarness(t, "vrchat", false)
	_, err := service.BeginLink(context.Background(), "corp", "/security", 5, "session")
	public := authn.AsAuthError(err)
	if public == nil || public.Code != "provider_not_ready" || public.Details["federationName"] != "Corporate SSO" {
		t.Fatalf("error = %#v", public)
	}
}

func TestServiceUnknownOrDisabledProviderStaysUnnamed(t *testing.T) {
	for _, change := range []string{"unknown", "disabled"} {
		t.Run(change, func(t *testing.T) {
			service, _, _, loader := newNamedServiceHarness(t, "fake", true)
			begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
			if err != nil {
				t.Fatal(err)
			}
			if change == "unknown" {
				loader.bySlugErr = ErrUnknownProvider
			} else {
				loader.provider.Disabled = true
			}
			_, err = service.VerifyFlow(context.Background(), AdvanceRequest{
				FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
				ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect},
			})
			public := authn.AsAuthError(err)
			if public == nil || public.Code != "federation_state_invalid" || len(public.Details) != 0 {
				t.Fatalf("error = %#v", public)
			}
		})
	}

	service, _, _, loader := newNamedServiceHarness(t, "fake", true)
	loader.bySlugErr = ErrUnknownProvider
	if _, err := service.BeginPublic(context.Background(), "missing", "/", false); !errors.Is(err, ErrUnknownProvider) {
		t.Fatalf("unknown slug error = %v", err)
	}
}

// TestServiceRedirectSecurityFailureConsumesFlow covers PHB-279: after an
// issuer, nonce or signature check fails, the same state cannot be presented
// again, so its nonce and PKCE verifier are not usable a second time.
func TestServiceRedirectSecurityFailureConsumesFlow(t *testing.T) {
	for _, reason := range []FailureReason{FailureIssuerMismatch, FailureCodeExchange, FailureStateInvalid} {
		t.Run(string(reason), func(t *testing.T) {
			service, adapter, resolver, store := newServiceHarness(t)
			adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
				return AdvanceResult{}, NewFailure(reason, nil)
			}
			begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
			if err != nil {
				t.Fatal(err)
			}
			request := AdvanceRequest{
				FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
				ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionRedirect},
			}
			if _, err := service.VerifyFlow(context.Background(), request); err == nil {
				t.Fatal("failed check accepted")
			}
			if _, err := store.Get(context.Background(), FlowKey(begin.FlowID)); !errors.Is(err, kv.ErrKeyNotFound) {
				t.Fatalf("flow survived a failed check: %v", err)
			}
			adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
				return AdvanceResult{Identity: &VerifiedIdentity{Issuer: "iss", Subject: "sub", AMR: []string{"fake"}}}, nil
			}
			calls := adapter.calls
			if _, err := service.VerifyFlow(context.Background(), request); err == nil {
				t.Fatal("state replayed after a failed check")
			}
			if adapter.calls != calls || resolver.calls != 0 {
				t.Fatalf("replay reached the adapter or resolver: adapter=%d->%d resolver=%d", calls, adapter.calls, resolver.calls)
			}
		})
	}
}

// TestServiceLocalStepSecurityFailureConsumesFlow: a local step is retried
// only for failures the reader can fix; a proof or state that does not match
// what this server issued ends the flow.
func TestServiceLocalStepSecurityFailureConsumesFlow(t *testing.T) {
	for _, test := range []struct {
		reason  FailureReason
		restore bool
	}{
		{FailureVRChatProofMissing, true},
		{FailureUpstreamUnavailable, true},
		{FailureVRChatIdentityInvalid, false},
		{FailureStateInvalid, false},
		{FailureActionInvalid, false},
	} {
		t.Run(string(test.reason), func(t *testing.T) {
			service, adapter, _, store := newServiceHarness(t)
			adapter.advance = func(_ json.RawMessage, _ ActionInput) (AdvanceResult, error) {
				return AdvanceResult{}, NewFailure(test.reason, nil)
			}
			adapter.beginAction = NextAction{Kind: ActionPublishProof, Public: map[string]any{"proof": "abc"}}
			begin, err := service.BeginPublic(context.Background(), "corp", "/", false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.VerifyFlow(context.Background(), AdvanceRequest{
				FlowID: begin.FlowID, BrowserToken: begin.BrowserToken,
				ProviderSlug: "corp", Protocol: "fake", CallbackRoute: CallbackRoutePublic, Input: ActionInput{Kind: ActionPublishProof},
			}); err == nil {
				t.Fatal("failure accepted")
			}
			_, err = store.Get(context.Background(), FlowKey(begin.FlowID))
			if restored := err == nil; restored != test.restore {
				t.Fatalf("flow restored = %v, want %v (err %v)", restored, test.restore, err)
			}
		})
	}
}
