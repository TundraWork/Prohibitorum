package federation

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"prohibitorum/pkg/kv"
	"strings"
	"time"
)

const (
	maxAdapterStateBytes = 4 << 10
	maxPublicStateBytes  = 4 << 10
)

// AppRef names the registered application a sign-in continues to: the owner
// kind ("oidc_client" or "saml_sp"), its id, and the host the user returns to.
// It is resolved once when the flow begins, because the state that lets a
// forward-auth bounce be named expires well before an upstream sign-in may
// finish; the pages after it read the application's current name and icon
// from the reference.
type AppRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Host string `json:"host,omitempty"`
}

func (a *AppRef) valid() bool {
	if a == nil {
		return true
	}
	return (a.Kind == "oidc_client" || a.Kind == "saml_sp") && a.ID != "" && len(a.ID) <= 255 && len(a.Host) <= 255
}

type FlowState struct {
	ProviderID   int64  `json:"provider_id"`
	ProviderSlug string `json:"provider_slug"`
	Protocol     string `json:"protocol"`
	Intent       Intent `json:"intent"`
	ReturnTo     string `json:"return_to"`
	// App is the application ReturnTo continues to, when it names one.
	App *AppRef `json:"app,omitempty"`
	// Remember carries the login page's "keep me signed in" choice to the
	// session issued at callback completion.
	Remember        bool            `json:"remember,omitempty"`
	BrowserDigest   string          `json:"browser_digest"`
	LinkAccountID   *int32          `json:"link_account_id,omitempty"`
	LinkSessionID   string          `json:"link_session_id,omitempty"`
	EnrollmentToken string          `json:"enrollment_token,omitempty"`
	ExpiresAt       time.Time       `json:"expires_at"`
	AdapterState    json.RawMessage `json:"adapter_state"`
	CurrentAction   NextAction      `json:"current_action"`
}

func (s FlowState) Encode() (string, error) {
	if err := validateFlowState(s); err != nil {
		return "", err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return "", fmt.Errorf("federation: encode flow state: %w", err)
	}
	return string(raw), nil
}

func DecodeFlowState(raw string) (*FlowState, error) {
	var state FlowState
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return nil, fmt.Errorf("federation: decode flow state: %w", err)
	}
	if err := validateFlowState(state); err != nil {
		return nil, err
	}
	return &state, nil
}

func validateFlowState(state FlowState) error {
	if state.ProviderID <= 0 || state.ProviderSlug == "" || !protocolNameRE.MatchString(state.Protocol) {
		return errors.New("federation: missing provider binding")
	}
	switch state.Intent {
	case IntentLogin, IntentLink, IntentInvite:
	default:
		return errors.New("federation: invalid flow intent")
	}
	if state.BrowserDigest == "" {
		return errors.New("federation: missing browser binding")
	}
	if !state.App.valid() {
		return errors.New("federation: invalid application reference")
	}
	if state.ExpiresAt.IsZero() {
		return errors.New("federation: missing flow expiry")
	}
	if len(state.AdapterState) > maxAdapterStateBytes {
		return errors.New("federation: adapter state too large")
	}
	if len(state.AdapterState) == 0 || !json.Valid(state.AdapterState) {
		return errors.New("federation: invalid adapter state")
	}
	if err := validateStoredAction(state.CurrentAction); err != nil {
		return err
	}
	if state.Intent == IntentLink {
		if state.LinkAccountID == nil || *state.LinkAccountID <= 0 || state.LinkSessionID == "" {
			return errors.New("federation: missing link binding")
		}
	} else if state.LinkAccountID != nil || state.LinkSessionID != "" {
		return errors.New("federation: unexpected link binding")
	}
	if state.Intent == IntentInvite {
		if state.EnrollmentToken == "" {
			return errors.New("federation: missing enrollment binding")
		}
	} else if state.EnrollmentToken != "" {
		return errors.New("federation: unexpected enrollment binding")
	}
	return nil
}

func validateStoredAction(action NextAction) error {
	switch action.Kind {
	case ActionRedirect:
		if action.URL == "" {
			return errors.New("federation: redirect action missing URL")
		}
	case ActionCollectIdentity, ActionPublishProof:
		if action.URL != "" {
			return errors.New("federation: local action cannot contain URL")
		}
	default:
		return errors.New("federation: invalid action kind")
	}
	raw, err := json.Marshal(action.Public)
	if err != nil {
		return fmt.Errorf("federation: encode public action: %w", err)
	}
	if len(raw) > maxPublicStateBytes {
		return errors.New("federation: public action too large")
	}
	return nil
}

func validateAdapterAction(action NextAction) error {
	if action.Public != nil {
		if _, reserved := action.Public["requiresLocalUsername"]; reserved {
			return errors.New("federation: adapter used reserved public key")
		}
	}
	return validateStoredAction(action)
}

func validateAdapterState(state json.RawMessage) error {
	if len(state) == 0 || !json.Valid(state) {
		return errors.New("federation: invalid adapter state")
	}
	if len(state) > maxAdapterStateBytes {
		return errors.New("federation: adapter state too large")
	}
	return nil
}

// FlowKey, FlowLockKey and ConfirmKey store a flow or confirmation under the
// digest of its token (kv.TokenKey), never the token itself.
func FlowKey(token string) string     { return kv.TokenKey("federation:flow:", token) }
func FlowLockKey(token string) string { return FlowKey(token) + ":lock" }
func ConfirmKey(token string) string  { return kv.TokenKey("federation:confirm:", token) }

func BrowserDigest(token string) string {
	digest := sha256.Sum256([]byte(token))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func BrowserBindingOK(expectedDigest, browserToken string) bool {
	if expectedDigest == "" || browserToken == "" {
		return false
	}
	actual := BrowserDigest(browserToken)
	return subtle.ConstantTimeCompare([]byte(expectedDigest), []byte(actual)) == 1
}

type ConfirmGrant struct {
	AccountID    int32  `json:"account_id"`
	IdentityID   int64  `json:"identity_id"`
	ProviderID   int64  `json:"provider_id"`
	ProviderSlug string `json:"provider_slug"`
	ReturnTo     string `json:"return_to"`
	// App is the application ReturnTo continues to, carried from the flow.
	App *AppRef `json:"app,omitempty"`
	// Remember carries the login page's "keep me signed in" choice to the
	// session issued when the grant is confirmed.
	Remember      bool     `json:"remember,omitempty"`
	BrowserDigest string   `json:"browser_digest"`
	AMR           []string `json:"amr,omitempty"`
	// OfferLocalSignin marks an account minted through an invite + provider:
	// the confirm response then points /welcome at the one-time
	// "add local sign-in" step instead of straight at return_to.
	OfferLocalSignin bool `json:"offer_local_signin,omitempty"`
}

func (g ConfirmGrant) Encode() (string, error) {
	if g.AccountID <= 0 || g.IdentityID <= 0 || g.ProviderID <= 0 || g.ProviderSlug == "" || g.BrowserDigest == "" || !g.App.valid() {
		return "", errors.New("federation: invalid confirmation grant")
	}
	raw, err := json.Marshal(g)
	if err != nil {
		return "", fmt.Errorf("federation: encode confirmation grant: %w", err)
	}
	return string(raw), nil
}

func DecodeConfirmGrant(raw string) (*ConfirmGrant, error) {
	var grant ConfirmGrant
	if err := json.Unmarshal([]byte(raw), &grant); err != nil {
		return nil, fmt.Errorf("federation: decode confirmation grant: %w", err)
	}
	if _, err := grant.Encode(); err != nil {
		return nil, err
	}
	return &grant, nil
}
