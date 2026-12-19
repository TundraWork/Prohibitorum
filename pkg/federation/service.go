package federation

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/kv"
	"prohibitorum/pkg/logx"
	"prohibitorum/pkg/weberr"

	"github.com/sirupsen/logrus"
)

const maxLeaseCleanupTimeout = 5 * time.Second

var (
	ErrKVUnavailable   = errors.New("federation: kv unavailable")
	ErrProviderUnready = errors.New("federation: provider unready")
)

type ProviderLoader interface {
	BySlug(context.Context, string) (Provider, error)
	ByBinding(context.Context, int64, string, string) (Provider, error)
	InviteProvider(context.Context, string, string) (Provider, error)
}

type ServiceConfig struct {
	StateTTL     time.Duration
	LockTTL      time.Duration
	PublicOrigin string
	Audit        audit.Writer
}

type BeginResult struct {
	FlowID       string
	BrowserToken string
	Action       NextAction
}

type FlowView struct {
	FlowID              string
	Intent              Intent
	ProviderSlug        string
	ProviderDisplayName string
	Protocol            string
	Action              NextAction
	ExpiresAt           time.Time
	// App is the application the sign-in continues to, when it names one.
	App *AppRef
}

type FlowReadRequest struct {
	FlowID        string
	BrowserToken  string
	CallbackRoute CallbackRoute
	AccountID     *int32
	SessionID     string
}

type AdvanceRequest struct {
	FlowID        string
	BrowserToken  string
	ProviderSlug  string
	Protocol      string
	CallbackRoute CallbackRoute
	AccountID     *int32
	SessionID     string
	Input         ActionInput
	// AccountLimitReached is set when the browser the flow completes in
	// cannot take another account; see ResolveContext.AccountLimitReached.
	AccountLimitReached bool
}

type avatarRefresher interface {
	Refresh(context.Context, int32, Provider, AvatarDelivery, AvatarResolver)
}

type Service struct {
	registry  *Registry
	providers ProviderLoader
	kv        kv.Store
	resolver  IdentityResolver
	avatar    avatarRefresher
	audit     audit.Writer
	config    ServiceConfig
	now       func() time.Time
	// resolveApp names the application a return_to continues to; nil leaves
	// flows without one.
	resolveApp func(ctx context.Context, returnTo string) *AppRef
}

type flowLease struct {
	ctx               context.Context
	cancel            context.CancelFunc
	maintenanceCtx    context.Context
	cancelMaintenance context.CancelFunc
	store             kv.Store
	key               string
	owner             string
	ttl               time.Duration
	stop              chan struct{}
	done              chan struct{}
	lost              chan struct{}
	releaseOnce       sync.Once
}

func NewService(registry *Registry, providers ProviderLoader, store kv.Store, resolver IdentityResolver, config ServiceConfig) *Service {
	if config.StateTTL <= 0 {
		config.StateTTL = 10 * time.Minute
	}
	if config.LockTTL <= 0 {
		config.LockTTL = 30 * time.Second
	}
	return &Service{registry: registry, providers: providers, kv: store, resolver: resolver, audit: config.Audit, config: config, now: time.Now}
}

func (s *Service) SetAvatarManager(manager avatarRefresher) {
	s.avatar = manager
}

// SetAppResolver injects the lookup of the application a flow's return_to
// continues to. The protocol packages that know applications import this one,
// so the server hands the lookup across.
func (s *Service) SetAppResolver(fn func(ctx context.Context, returnTo string) *AppRef) {
	s.resolveApp = fn
}

// EnabledProviderName returns the display name of the enabled provider with
// this slug, or "" when the slug is unknown, the provider is disabled, or the
// lookup fails. It is the same set the public provider list shows, so naming
// a provider in an error discloses nothing that list does not.
func (s *Service) EnabledProviderName(ctx context.Context, slug string) string {
	if slug == "" {
		return ""
	}
	provider, err := s.providers.BySlug(ctx, slug)
	if err != nil || provider.Disabled {
		return ""
	}
	return provider.DisplayName
}

// ProviderRelaysFragment reports whether this provider's authorization
// response arrives in the redirect fragment, so its callbacks may need the
// relay page before the query carries any parameters. It fails closed —
// unknown, disabled or unreadable providers get no relay page.
func (s *Service) ProviderRelaysFragment(ctx context.Context, slug string) bool {
	if slug == "" {
		return false
	}
	provider, err := s.providers.BySlug(ctx, slug)
	if err != nil || provider.Disabled {
		return false
	}
	definition, err := s.registry.Definition(provider.Protocol)
	if err != nil {
		return false
	}
	return definition.RelaysFragment(provider)
}

func (s *Service) BeginPublic(ctx context.Context, providerSlug, returnTo string, remember bool) (*BeginResult, error) {
	provider, err := s.providers.BySlug(ctx, providerSlug)
	if err != nil {
		return nil, err
	}
	if provider.Disabled {
		return nil, ErrUnknownProvider
	}
	if !provider.AllowSignIn {
		return nil, s.recordFailure(ctx, nil, nil, provider.Slug, provider.DisplayName, NewFailure(FailureSignInDisabled, map[string]any{
			"idp_slug": provider.Slug,
		}))
	}
	return s.begin(ctx, provider, IntentLogin, returnTo, nil, "", "", remember)
}

func (s *Service) BeginLink(ctx context.Context, providerSlug, returnTo string, accountID int32, sessionID string) (*BeginResult, error) {
	if accountID <= 0 || sessionID == "" {
		return nil, authn.ErrFederationStateInvalid()
	}
	return s.beginBySlug(ctx, providerSlug, IntentLink, returnTo, new(accountID), sessionID, "", false)
}

func (s *Service) BeginInvite(ctx context.Context, enrollmentToken, selectedSlug, returnTo string) (*BeginResult, error) {
	provider, err := s.providers.InviteProvider(ctx, enrollmentToken, selectedSlug)
	if err != nil {
		if _, _, _, _, ok := failureProjection(err); ok {
			return nil, s.recordFailure(ctx, nil, nil, "", "", err)
		}
		return nil, authn.ErrInviteRequired()
	}
	return s.begin(ctx, provider, IntentInvite, returnTo, nil, "", enrollmentToken, false)
}

func (s *Service) beginBySlug(ctx context.Context, providerSlug string, intent Intent, returnTo string, accountID *int32, sessionID, enrollmentToken string, remember bool) (*BeginResult, error) {
	provider, err := s.providers.BySlug(ctx, providerSlug)
	if err != nil {
		return nil, err
	}
	return s.begin(ctx, provider, intent, returnTo, accountID, sessionID, enrollmentToken, remember)
}

func (s *Service) begin(ctx context.Context, provider Provider, intent Intent, returnTo string, accountID *int32, sessionID, enrollmentToken string, remember bool) (*BeginResult, error) {
	definition, adapter, err := s.flowProvider(provider)
	if err != nil {
		return nil, err
	}
	if !definition.Ready(provider) {
		if provider.Protocol == "vrchat" {
			return nil, authn.WithFederation(authn.ErrProviderNotReady(), provider.Slug, provider.DisplayName)
		}
		return nil, ErrProviderUnready
	}
	flowID, err := randomToken()
	if err != nil {
		return nil, err
	}
	browserToken, err := randomToken()
	if err != nil {
		return nil, err
	}
	callbackURL := s.callbackURL(provider.Slug, intent)
	adapterState, action, err := adapter.Begin(ctx, provider, BeginContext{
		Intent: intent, FlowID: flowID, CallbackURL: callbackURL, ReturnTo: returnTo,
		LinkAccountID: accountID, LinkSessionID: sessionID, EnrollmentToken: enrollmentToken,
	})
	if err != nil {
		return nil, err
	}
	if err := validateAdapterState(adapterState); err != nil {
		return nil, err
	}
	if err := validateAdapterAction(action); err != nil {
		return nil, err
	}
	var app *AppRef
	if s.resolveApp != nil && returnTo != "" {
		app = s.resolveApp(ctx, returnTo)
	}
	expiresAt := s.now().Add(s.config.StateTTL).UTC()
	state := FlowState{
		ProviderID: provider.ID, ProviderSlug: provider.Slug, Protocol: provider.Protocol,
		Intent: intent, ReturnTo: returnTo, App: app, Remember: remember, BrowserDigest: BrowserDigest(browserToken),
		LinkAccountID: accountID, LinkSessionID: sessionID, EnrollmentToken: enrollmentToken,
		ExpiresAt: expiresAt, AdapterState: append(json.RawMessage(nil), adapterState...), CurrentAction: cloneAction(action),
	}
	raw, err := state.Encode()
	if err != nil {
		return nil, err
	}
	if err := s.kv.SetEx(ctx, FlowKey(flowID), raw, s.config.StateTTL); err != nil {
		return nil, fmt.Errorf("%w: stash flow: %v", ErrKVUnavailable, err)
	}
	return &BeginResult{FlowID: flowID, BrowserToken: browserToken, Action: cloneAction(action)}, nil
}

func (s *Service) ReadFlow(ctx context.Context, request FlowReadRequest) (*FlowView, error) {
	if !validFlowID(request.FlowID) || !validCallbackRoute(request.CallbackRoute) {
		return nil, authn.ErrFederationStateInvalid()
	}
	advance := AdvanceRequest{
		FlowID: request.FlowID, BrowserToken: request.BrowserToken, CallbackRoute: request.CallbackRoute,
		AccountID: request.AccountID, SessionID: request.SessionID,
	}
	_, state, provider, _, err := s.loadBoundFlow(ctx, advance)
	if err != nil {
		return nil, err
	}
	return flowView(request.FlowID, state, provider), nil
}

// LinkSessionID returns the session a link flow was started from, when
// flowID names a live link flow bound to browserToken; "" otherwise. Link
// callbacks are full-page navigations that cannot name their account, so the
// caller uses it to pick that session out of the browser's signed-in accounts.
func (s *Service) LinkSessionID(ctx context.Context, flowID, browserToken string) string {
	if !validFlowID(flowID) {
		return ""
	}
	raw, err := s.kv.Get(ctx, FlowKey(flowID))
	if err != nil {
		return ""
	}
	state, err := DecodeFlowState(raw)
	if err != nil || state.Intent != IntentLink || !BrowserBindingOK(state.BrowserDigest, browserToken) {
		return ""
	}
	return state.LinkSessionID
}

// CallbackError is a failed upstream callback together with the return_to of
// the flow it ended, so the error page can offer the way back to the sign-in
// that was under way.
type CallbackError struct {
	Err      error
	ReturnTo string
}

func (e *CallbackError) Error() string { return e.Err.Error() }
func (e *CallbackError) Unwrap() error { return e.Err }

func (s *Service) AdvanceCallback(ctx context.Context, request AdvanceRequest) (*CompletionResult, error) {
	// Read before the flow is consumed. Only the browser the flow is bound to
	// learns where it was going.
	returnTo := ""
	if raw, err := s.kv.Get(ctx, FlowKey(request.FlowID)); err == nil {
		if state, derr := DecodeFlowState(raw); derr == nil && BrowserBindingOK(state.BrowserDigest, request.BrowserToken) {
			returnTo = state.ReturnTo
		}
	}
	result, err := s.VerifyFlow(ctx, request)
	if err != nil && returnTo != "" {
		return nil, &CallbackError{Err: err, ReturnTo: returnTo}
	}
	return result, err
}

func (s *Service) PrepareFlow(ctx context.Context, request AdvanceRequest) (*FlowView, error) {
	if !validFlowID(request.FlowID) || !validCallbackRoute(request.CallbackRoute) {
		return nil, s.recordFailure(ctx, nil, &request, "", "", NewFailure(FailureStateInvalid, nil))
	}
	if _, err := s.kv.Get(ctx, FlowKey(request.FlowID)); err != nil {
		return nil, s.recordFailure(ctx, nil, &request, "", "", NewFailure(FailureStateInvalid, nil))
	}
	lease, err := s.lock(ctx, request.FlowID)
	if err != nil {
		return nil, err
	}
	defer lease.release()
	operationCtx := lease.ctx

	raw, state, provider, adapter, err := s.loadForAdvance(operationCtx, request)
	if err != nil {
		return nil, err
	}
	result, err := adapter.Advance(operationCtx, provider, append(json.RawMessage(nil), state.AdapterState...), request.Input)
	if leaseErr := lease.check(); leaseErr != nil {
		return nil, leaseErr
	}
	if err != nil {
		return nil, s.recordFailure(ctx, state, &request, provider.Slug, provider.DisplayName, err)
	}
	if result.Identity != nil || result.Next == nil || result.Avatar != nil {
		return nil, s.recordFailure(ctx, state, &request, provider.Slug, provider.DisplayName, NewFailure(FailureStateInvalid, nil))
	}
	if err := validateAdapterState(result.State); err != nil {
		return nil, err
	}
	if err := validateAdapterAction(*result.Next); err != nil {
		return nil, err
	}
	next := cloneAction(*result.Next)
	// Whether the identity already has an account is not answered here: the
	// caller has not proven the VRChat profile is theirs yet. A new account's
	// username is asked for after the proof, when VerifyFlow answers
	// local_username_required and restores the flow with the prompt.
	state.AdapterState = append(json.RawMessage(nil), result.State...)
	state.CurrentAction = next
	updated, err := state.Encode()
	if err != nil {
		return nil, err
	}
	remaining := state.ExpiresAt.Sub(s.now())
	if remaining <= 0 {
		return nil, authn.ErrFederationStateInvalid()
	}
	swapped, err := s.kv.FencedCompareAndSwap(operationCtx, lease.key, lease.owner, FlowKey(request.FlowID), raw, updated, remaining)
	if err != nil {
		return nil, fmt.Errorf("%w: advance flow: %v", ErrKVUnavailable, err)
	}
	if !swapped {
		return nil, authn.ErrFederationStateInvalid()
	}
	if state.Protocol == "vrchat" {
		s.recordVRChatTransition(ctx, "vrchat_proof_prepared", state, provider.Slug, "")
	}
	return flowView(request.FlowID, state, provider), nil
}

func (s *Service) VerifyFlow(ctx context.Context, request AdvanceRequest) (*CompletionResult, error) {
	if !validFlowID(request.FlowID) || !validCallbackRoute(request.CallbackRoute) {
		return nil, s.recordFailure(ctx, nil, &request, "", "", NewFailure(FailureStateInvalid, nil))
	}
	if _, err := s.kv.Get(ctx, FlowKey(request.FlowID)); err != nil {
		return nil, s.recordFailure(ctx, nil, &request, "", "", NewFailure(FailureStateInvalid, nil))
	}
	lease, err := s.lock(ctx, request.FlowID)
	if err != nil {
		return nil, err
	}
	defer lease.release()
	operationCtx := lease.ctx

	raw, state, provider, adapter, err := s.loadForAdvance(operationCtx, request)
	if err != nil {
		return nil, err
	}
	consumed, err := s.kv.FencedCompareAndDelete(operationCtx, lease.key, lease.owner, FlowKey(request.FlowID), raw)
	if err != nil {
		return nil, s.recordFailure(operationCtx, state, &request, provider.Slug, provider.DisplayName, fmt.Errorf("%w: consume flow", ErrKVUnavailable))
	}
	if !consumed {
		return nil, s.recordFailure(operationCtx, state, &request, provider.Slug, provider.DisplayName, NewFailure(FailureStateInvalid, nil))
	}

	result, err := adapter.Advance(operationCtx, provider, append(json.RawMessage(nil), state.AdapterState...), request.Input)
	if err != nil {
		return nil, s.restoreAfterFailure(operationCtx, request, provider.Slug, provider.DisplayName, state, raw, err, false)
	}
	if leaseErr := lease.check(); leaseErr != nil {
		return nil, s.restoreAfterFailure(operationCtx, request, provider.Slug, provider.DisplayName, state, raw, leaseErr, false)
	}
	if result.Identity == nil || result.Next != nil || len(result.State) != 0 {
		return nil, s.restoreAfterFailure(operationCtx, request, provider.Slug, provider.DisplayName, state, raw, NewFailure(FailureStateInvalid, nil), false)
	}
	// The sign-in switch may be flipped while the user sits at the upstream
	// provider; IntentLogin re-reads it here.
	if state.Intent == IntentLogin && !provider.AllowSignIn {
		return nil, s.restoreAfterFailure(operationCtx, request, provider.Slug, provider.DisplayName, state, raw, NewFailure(FailureSignInDisabled, map[string]any{
			"idp_slug": provider.Slug,
		}), false)
	}
	requireLocalUsername := state.Intent == IntentLogin && state.CurrentAction.Kind != ActionRedirect
	outcome, err := s.resolver.ResolveIdentity(operationCtx, provider, *result.Identity, ResolveContext{
		Intent: state.Intent, EnrollmentToken: state.EnrollmentToken, LocalUsername: request.Input.LocalUsername,
		LinkAccountID:        state.LinkAccountID,
		RequireLocalUsername: requireLocalUsername,
		AccountLimitReached:  request.AccountLimitReached,
		BrowserDigest:        state.BrowserDigest,
	})
	if err != nil {
		usernameRequired := requireLocalUsername && errors.Is(err, ErrLocalUsernameRequired)
		if usernameRequired && state.Protocol == "vrchat" {
			err = NewFailure(FailureLocalUsernameRequired, nil)
		}
		return nil, s.restoreAfterFailure(operationCtx, request, provider.Slug, provider.DisplayName, state, raw, err, usernameRequired)
	}
	if state.Protocol == "vrchat" {
		s.recordVRChatTransition(operationCtx, "vrchat_proof_verified", state, provider.Slug, "")
	}
	logFlowSuccess(operationCtx, state, &request, provider.Slug, result.Identity.UserInfoFallback)
	// The verify-then-create invite result carries only its enrollment grant;
	// the account-shaped fields belong to the provisioned path.
	completion := &CompletionResult{
		Intent: state.Intent, AccountID: outcome.AccountID, IdentityID: outcome.IdentityID,
		ProviderID: provider.ID, ProviderSlug: provider.Slug, ReturnTo: state.ReturnTo,
		App: state.App, Remember: state.Remember, Enrollment: outcome.Enrollment,
		AMR: append([]string(nil), outcome.AMR...), IsNew: outcome.IsNew,
		Confirmed:        outcome.Confirmed,
		OfferLocalSignin: outcome.OfferLocalSignin,
	}
	if outcome.Enrollment != nil {
		return completion, nil
	}
	// The flow is already consumed and the lease keeps renewing, so the fetch
	// can take its time without affecting the flow.
	if s.avatar != nil && outcome.AccountID > 0 {
		delivery := AvatarDelivery{URL: result.Identity.AvatarURL}
		if result.Avatar != nil {
			delivery = *result.Avatar
		}
		avatarResolver, _ := adapter.(AvatarResolver)
		s.avatar.Refresh(operationCtx, outcome.AccountID, provider, delivery, avatarResolver)
	}
	return completion, nil
}

func (s *Service) CreateConfirmGrant(ctx context.Context, accountID int32, identityID, providerID int64, providerSlug, returnTo string, app *AppRef, amr []string, offerLocalSignin, remember bool) (token, browserToken string, err error) {
	token, err = randomToken()
	if err != nil {
		return "", "", err
	}
	browserToken, err = randomToken()
	if err != nil {
		return "", "", err
	}
	grant := ConfirmGrant{
		AccountID: accountID, IdentityID: identityID, ProviderID: providerID,
		ProviderSlug: providerSlug, ReturnTo: returnTo, App: app, BrowserDigest: BrowserDigest(browserToken),
		AMR: append([]string(nil), amr...), OfferLocalSignin: offerLocalSignin, Remember: remember,
	}
	raw, err := grant.Encode()
	if err != nil {
		return "", "", err
	}
	if err := s.kv.SetEx(ctx, ConfirmKey(token), raw, 15*time.Minute); err != nil {
		return "", "", fmt.Errorf("%w: store confirmation grant: %v", ErrKVUnavailable, err)
	}
	return token, browserToken, nil
}

func (s *Service) PopConfirmGrant(ctx context.Context, token, browserToken string) (*ConfirmGrant, error) {
	raw, err := s.kv.Pop(ctx, ConfirmKey(token))
	if err != nil {
		return nil, authn.ErrFederationStateInvalid()
	}
	grant, err := DecodeConfirmGrant(raw)
	if err != nil || !BrowserBindingOK(grant.BrowserDigest, browserToken) {
		return nil, authn.ErrFederationStateInvalid()
	}
	return grant, nil
}

func (s *Service) PeekConfirmGrant(ctx context.Context, token, browserToken string) (*ConfirmGrant, error) {
	raw, err := s.kv.Get(ctx, ConfirmKey(token))
	if err != nil {
		return nil, authn.ErrFederationStateInvalid()
	}
	grant, err := DecodeConfirmGrant(raw)
	if err != nil || !BrowserBindingOK(grant.BrowserDigest, browserToken) {
		return nil, authn.ErrFederationStateInvalid()
	}
	return grant, nil
}

func (s *Service) loadForAdvance(ctx context.Context, request AdvanceRequest) (string, *FlowState, Provider, Adapter, error) {
	raw, state, provider, adapter, err := s.loadBoundFlow(ctx, request)
	if err != nil {
		return "", nil, Provider{}, nil, err
	}
	localRoute := request.CallbackRoute == CallbackRouteLocal
	if localRoute && (request.ProviderSlug != "" || request.Protocol != "") ||
		!localRoute && (state.ProviderSlug != request.ProviderSlug || request.Protocol != "" && state.Protocol != request.Protocol) {
		return "", nil, Provider{}, nil, s.recordFailure(ctx, state, &request, state.ProviderSlug, provider.DisplayName, NewFailure(FailureStateInvalid, nil))
	}
	if state.CurrentAction.Kind != request.Input.Kind {
		reason := FailureStateInvalid
		if localRoute {
			reason = FailureActionInvalid
		}
		return "", nil, Provider{}, nil, s.recordFailure(ctx, state, &request, state.ProviderSlug, provider.DisplayName, NewFailure(reason, nil))
	}
	return raw, state, provider, adapter, nil
}

func (s *Service) loadBoundFlow(ctx context.Context, request AdvanceRequest) (string, *FlowState, Provider, Adapter, error) {
	raw, err := s.kv.Get(ctx, FlowKey(request.FlowID))
	if err != nil {
		return "", nil, Provider{}, nil, s.recordFailure(ctx, nil, &request, "", "", NewFailure(FailureStateInvalid, nil))
	}
	state, err := DecodeFlowState(raw)
	if err != nil || !state.ExpiresAt.After(s.now()) {
		return "", nil, Provider{}, nil, s.recordFailure(ctx, nil, &request, "", "", NewFailure(FailureStateInvalid, nil))
	}
	if !callbackRouteAllowsIntent(request.CallbackRoute, state.Intent) {
		return "", nil, Provider{}, nil, s.recordFailure(ctx, state, &request, state.ProviderSlug, "", NewFailure(FailureStateInvalid, nil))
	}
	if !BrowserBindingOK(state.BrowserDigest, request.BrowserToken) {
		return "", nil, Provider{}, nil, s.recordFailure(ctx, state, &request, state.ProviderSlug, "", NewFailure(FailureBrowserBindingMismatch, nil))
	}
	if state.Intent == IntentLink {
		if request.AccountID == nil || state.LinkAccountID == nil || *request.AccountID != *state.LinkAccountID || request.SessionID == "" || request.SessionID != state.LinkSessionID {
			var stateAccountID any
			if state.LinkAccountID != nil {
				stateAccountID = *state.LinkAccountID
			}
			return "", nil, Provider{}, nil, s.recordFailure(ctx, state, &request, state.ProviderSlug, "", NewFailure(FailureSessionSwap, map[string]any{
				"state_account_id": stateAccountID,
			}))
		}
	}
	provider, err := s.providers.ByBinding(ctx, state.ProviderID, state.ProviderSlug, state.Protocol)
	if err != nil || provider.Disabled {
		return "", nil, Provider{}, nil, s.recordFailure(ctx, state, &request, state.ProviderSlug, "", NewFailure(FailureProviderUnavailable, nil))
	}
	definition, adapter, err := s.flowProvider(provider)
	if err != nil {
		return "", nil, Provider{}, nil, s.recordFailure(ctx, state, &request, state.ProviderSlug, provider.DisplayName, NewFailure(FailureProviderUnavailable, nil))
	}
	if !definition.Ready(provider) {
		reason := FailureProviderUnavailable
		if state.Protocol == "vrchat" {
			reason = FailureVRChatProviderNotReady
		}
		return "", nil, Provider{}, nil, s.recordFailure(ctx, state, &request, state.ProviderSlug, provider.DisplayName, NewFailure(reason, nil))
	}
	return raw, state, provider, adapter, nil
}

// recordFailure logs and audits a flow failure and returns its public error.
// providerName is the display name of a provider that is loaded and enabled,
// or "" when the provider is unknown; named public codes carry it as
// federationName, whether they come from the failure policy or pass through
// unchanged from the resolver.
func (s *Service) recordFailure(ctx context.Context, state *FlowState, request *AdvanceRequest, providerSlug, providerName string, err error) error {
	reason, extra, publicErr, cause, ok := failureProjection(err)
	if state != nil && state.Protocol == "vrchat" {
		s.recordVRChatFailure(ctx, state, providerSlug, err)
		if ok {
			logFlowFailure(ctx, reason, cause, providerSlug, request)
			return authn.WithFederation(publicErr, providerSlug, providerName)
		}
		return authn.WithFederation(err, providerSlug, providerName)
	}
	if !ok {
		return authn.WithFederation(err, providerSlug, providerName)
	}
	logFlowFailure(ctx, reason, cause, providerSlug, request)
	detail := map[string]any{"reason": string(reason)}
	if providerSlug != "" {
		detail["idp_slug"] = providerSlug
	}
	for key, value := range extra {
		detail[key] = value
	}
	var accountID *int32
	if request != nil && request.CallbackRoute == CallbackRouteLink && request.AccountID != nil {
		accountID = new(*request.AccountID)
	}
	audit.RecordOrLog(ctx, s.audit, audit.Record{
		AccountID: accountID,
		Factor:    audit.FactorFederationOIDC,
		Event:     audit.EventFail,
		Detail:    detail,
	})
	return authn.WithFederation(publicErr, providerSlug, providerName)
}

func (s *Service) recordVRChatFailure(ctx context.Context, state *FlowState, providerSlug string, err error) {
	s.recordVRChatTransition(ctx, "vrchat_proof_failed", state, providerSlug, vrchatFailureCategory(err))
}

// logFlowFailure emits the operator-facing federation_flow_failure log line
// at the federation log boundary. It carries the raw upstream error text
// (cause) so operators can diagnose upstream rejections; per the card
// decision the cause goes only to logs — never to the audit Detail, the
// database, or the wire. request_id is the only key correlating this line
// with the HTTP boundary's `auth error redirect` entry.
func logFlowFailure(ctx context.Context, reason FailureReason, cause error, providerSlug string, request *AdvanceRequest) {
	fields := logrus.Fields{"event": "federation_flow_failure", "reason": string(reason)}
	if providerSlug != "" {
		fields["idp_slug"] = providerSlug
	}
	if request != nil {
		fields["flow_id"] = request.FlowID
	}
	if id := weberr.RequestIDFromContext(ctx); id != "" {
		fields["request_id"] = id
	}
	if cause != nil {
		fields["upstream_error"] = cause.Error()
	}
	logx.WithContext(ctx).WithFields(fields).Warn("federation flow failed")
}

func logFlowSuccess(ctx context.Context, state *FlowState, request *AdvanceRequest, providerSlug string, userInfoFallback bool) {
	if !userInfoFallback {
		return
	}
	fields := logrus.Fields{"event": "federation_flow_success"}
	if providerSlug != "" {
		fields["idp_slug"] = providerSlug
	}
	if state != nil {
		fields["intent"] = string(state.Intent)
		fields["protocol"] = state.Protocol
	}
	if request != nil {
		fields["flow_id"] = request.FlowID
	}
	if id := weberr.RequestIDFromContext(ctx); id != "" {
		fields["request_id"] = id
	}
	fields["fallback"] = "userinfo"
	logx.WithContext(ctx).WithFields(fields).Info("federation flow succeeded")
}

func vrchatFailureCategory(err error) string {
	if errors.Is(err, ErrKVUnavailable) {
		return "kv_unavailable"
	}
	if errors.Is(err, ErrLocalUsernameRequired) {
		return "local_username_required"
	}

	if reason, ok := FailureReasonOf(err); ok {
		switch reason {
		case FailureStateInvalid,
			FailureBrowserBindingMismatch,
			FailureProviderUnavailable,
			FailureActionInvalid,
			FailureIssuerMismatch,
			FailureTokenEndpointDrift,
			FailureCodeExchange,
			FailureSteamVerification,
			FailureSessionSwap,
			FailureEmailNotVerified,
			FailureDomainNotAllowed,
			FailureLinkConflict,
			FailureLinkInsert,
			FailureInviteLookup,
			FailureInviteWrongIntent,
			FailureInviteConsumed,
			FailureInviteExpired,
			FailureInviteNotFederated,
			FailureVRChatIdentityInvalid,
			FailureVRChatProofMissing,
			FailureVRChatProviderNotReady,
			FailureUpstreamRateLimited,
			FailureUpstreamUnavailable:
			return string(reason)
		}
	}
	if authErr := authn.AsAuthError(err); authErr != nil {
		switch authErr.Code {
		case "username_collision",
			"invalid_username",
			"bad_credentials",
			"invite_required",
			"link_required",
			"email_not_verified",
			"federation_state_invalid",
			"provider_not_ready",
			"upstream_rate_limited",
			"upstream_temporarily_unavailable",
			"vrchat_identity_invalid",
			"vrchat_proof_missing":
			return authErr.Code
		}
	}
	var databaseErr interface{ SQLState() string }
	if errors.As(err, &databaseErr) && databaseErr.SQLState() != "" {
		return "database_unavailable"
	}
	return "resolution_failed"
}

func (s *Service) recordVRChatTransition(ctx context.Context, event string, state *FlowState, providerSlug, category string) {
	detail := map[string]any{
		"provider_slug": providerSlug,
		"intent":        string(state.Intent),
	}
	if category != "" {
		detail["category"] = category
	}
	audit.RecordOrLog(ctx, s.audit, audit.Record{
		Factor: audit.FactorFederationOIDC,
		Event:  event,
		Detail: detail,
	})
}

// restoreAfterFailure answers a failed verify on a flow it has already
// consumed, putting the flow back only when the reader can still finish it
// (retryable): a local username to supply, or a local step such as a VRChat
// proof to check again. A flow waiting on a redirect stays consumed, since the
// upstream response it carried is single-use, and so does any flow that failed
// a security check: its state, nonce and PKCE verifier are never offered to
// another callback.
func (s *Service) restoreAfterFailure(ctx context.Context, request AdvanceRequest, providerSlug, providerName string, state *FlowState, originalRaw string, cause error, requireUsername bool) error {
	retryable := requireUsername || state.CurrentAction.Kind != ActionRedirect && !failedSecurityCheck(cause)
	if state.Protocol != "vrchat" {
		publicErr := s.recordFailure(ctx, state, &request, providerSlug, providerName, cause)
		if !retryable {
			return publicErr
		}
		return s.restore(ctx, request.FlowID, state, originalRaw, publicErr, requireUsername)
	}
	publicErr := cause
	reason, _, projected, projCause, ok := failureProjection(cause)
	if ok {
		logFlowFailure(ctx, reason, projCause, providerSlug, &request)
		switch reason {
		case FailureLocalUsernameRequired:
			// Preserve the typed flow failure: it unwraps to both the stable
			// public AuthError and the resolver sentinel used by retry logic.
		case FailureLinkConflict:
			publicErr = authn.ErrFederationIdentityConflict(providerSlug, providerName)
		default:
			publicErr = projected
		}
	}
	publicErr = authn.WithFederation(publicErr, providerSlug, providerName)
	if !retryable {
		s.recordVRChatFailure(ctx, state, providerSlug, cause)
		return publicErr
	}
	restored := s.restore(ctx, request.FlowID, state, originalRaw, publicErr, requireUsername)
	auditCause := cause
	if errors.Is(restored, ErrKVUnavailable) {
		auditCause = restored
	}
	s.recordVRChatFailure(ctx, state, providerSlug, auditCause)
	return restored
}

// failedSecurityCheck reports a failure that says the flow or the proof was
// not what this server issued, as opposed to one the reader can retry: a
// proof not yet published, a username to choose, an upstream that is busy.
func failedSecurityCheck(err error) bool {
	reason, ok := FailureReasonOf(err)
	if !ok {
		return false
	}
	switch reason {
	case FailureStateInvalid, FailureActionInvalid, FailureBrowserBindingMismatch,
		FailureSessionSwap, FailureIssuerMismatch, FailureVRChatIdentityInvalid:
		return true
	}
	return false
}

func (s *Service) restore(ctx context.Context, flowID string, state *FlowState, originalRaw string, cause error, requireUsername bool) error {
	remaining := state.ExpiresAt.Sub(s.now())
	if remaining <= 0 {
		return cause
	}
	raw := originalRaw
	if requireUsername {
		restored := *state
		restored.AdapterState = append(json.RawMessage(nil), state.AdapterState...)
		restored.CurrentAction = cloneAction(state.CurrentAction)
		if restored.CurrentAction.Public == nil {
			restored.CurrentAction.Public = make(map[string]any)
		}
		restored.CurrentAction.Public["requiresLocalUsername"] = true
		encoded, err := restored.Encode()
		if err != nil {
			return fmt.Errorf("%w: restore encoding: %v", ErrKVUnavailable, err)
		}
		raw = encoded
	}
	cleanupCtx, cancel := detachedCleanupContext(ctx, s.config.LockTTL)
	defer cancel()
	if err := s.kv.SetEx(cleanupCtx, FlowKey(flowID), raw, remaining); err != nil {
		return fmt.Errorf("%w: restore flow: %v", ErrKVUnavailable, err)
	}
	return cause
}

func (s *Service) lock(ctx context.Context, flowID string) (*flowLease, error) {
	if !validFlowID(flowID) {
		return nil, authn.ErrFederationStateInvalid()
	}
	owner, err := randomToken()
	if err != nil {
		return nil, err
	}
	operationCtx, cancelOperation := context.WithCancel(ctx)
	maintenanceCtx, cancelMaintenance := context.WithCancel(context.WithoutCancel(ctx))
	key := FlowLockKey(flowID)
	locked, err := s.kv.SetNX(ctx, key, owner, s.config.LockTTL)
	if err != nil {
		cancelMaintenance()
		cancelOperation()
		return nil, fmt.Errorf("%w: lock flow: %v", ErrKVUnavailable, err)
	}
	if !locked {
		cancelMaintenance()
		cancelOperation()
		return nil, authn.ErrFederationStateInvalid()
	}
	lease := &flowLease{
		ctx: operationCtx, cancel: cancelOperation,
		maintenanceCtx: maintenanceCtx, cancelMaintenance: cancelMaintenance,
		store: s.kv, key: key, owner: owner,
		ttl: s.config.LockTTL, stop: make(chan struct{}), done: make(chan struct{}),
		lost: make(chan struct{}),
	}
	go lease.renew()
	return lease, nil
}

func (l *flowLease) renew() {
	defer close(l.done)
	interval := l.ttl / 3
	if interval <= 0 {
		interval = l.ttl
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			renewCtx, cancel := context.WithTimeout(l.maintenanceCtx, boundedLeaseCleanupTimeout(l.ttl))
			renewed, err := l.store.CompareAndSwap(renewCtx, l.key, l.owner, l.owner, l.ttl)
			cancel()
			if err != nil || !renewed {
				select {
				case <-l.stop:
					return
				default:
					close(l.lost)
					l.cancel()
					return
				}
			}
		case <-l.stop:
			return
		case <-l.maintenanceCtx.Done():
			return
		}
	}
}

func (l *flowLease) check() error {
	select {
	case <-l.lost:
		return fmt.Errorf("%w: flow lease lost", ErrKVUnavailable)
	default:
		return nil
	}
}

func (l *flowLease) release() {
	l.releaseOnce.Do(func() {
		close(l.stop)
		l.cancelMaintenance()
		l.cancel()
		<-l.done
		releaseCtx, cancel := detachedCleanupContext(l.ctx, l.ttl)
		defer cancel()
		_, _ = l.store.CompareAndDelete(releaseCtx, l.key, l.owner)
	})
}

func detachedCleanupContext(parent context.Context, ttl time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), boundedLeaseCleanupTimeout(ttl))
}

func boundedLeaseCleanupTimeout(ttl time.Duration) time.Duration {
	if ttl > 0 && ttl < maxLeaseCleanupTimeout {
		return ttl
	}
	return maxLeaseCleanupTimeout
}

func (s *Service) flowProvider(provider Provider) (Definition, Adapter, error) {
	if provider.Disabled {
		return nil, nil, ErrUnknownProvider
	}
	definition, err := s.registry.Definition(provider.Protocol)
	if err != nil {
		return nil, nil, err
	}
	adapter, err := s.registry.Adapter(provider.Protocol)
	if err != nil {
		return nil, nil, err
	}
	return definition, adapter, nil
}

func validCallbackRoute(route CallbackRoute) bool {
	return route == CallbackRoutePublic || route == CallbackRouteLink || route == CallbackRouteLocal
}

func callbackRouteAllowsIntent(route CallbackRoute, intent Intent) bool {
	switch route {
	case CallbackRoutePublic:
		return intent == IntentLogin || intent == IntentInvite
	case CallbackRouteLink:
		return intent == IntentLink
	case CallbackRouteLocal:
		return intent == IntentLogin || intent == IntentInvite || intent == IntentLink
	default:
		return false
	}
}

func (s *Service) callbackURL(slug string, intent Intent) string {
	origin := strings.TrimRight(s.config.PublicOrigin, "/")
	escapedSlug := url.PathEscape(slug)
	if intent == IntentLink {
		return origin + "/api/prohibitorum/me/identities/link/" + escapedSlug + "/callback"
	}
	return origin + "/api/prohibitorum/auth/federation/" + escapedSlug + "/callback"
}

func flowView(flowID string, state *FlowState, provider Provider) *FlowView {
	return &FlowView{
		FlowID: flowID, Intent: state.Intent, ProviderSlug: provider.Slug,
		ProviderDisplayName: provider.DisplayName, Protocol: provider.Protocol,
		Action: cloneAction(state.CurrentAction), ExpiresAt: state.ExpiresAt, App: state.App,
	}
}

func cloneAction(action NextAction) NextAction {
	clone := action
	if action.Public != nil {
		clone.Public = make(map[string]any, len(action.Public))
		for key, value := range action.Public {
			clone.Public[key] = value
		}
	}
	return clone
}

func validFlowID(flowID string) bool {
	if len(flowID) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(flowID)
	return err == nil && len(decoded) == 32
}

func randomToken() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("federation: random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(bytes), nil
}
