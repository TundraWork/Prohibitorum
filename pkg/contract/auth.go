package contract

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"prohibitorum/pkg/branding"
	"prohibitorum/pkg/preferences"
)

// AuthKind discriminates the AuthRequirement variants.
type AuthKind uint8

const (
	AuthPublic AuthKind = iota
	AuthSession
	AuthAdmin
)

// AuthRequirement declares what authentication / authorization a Huma operation
// expects. Producers attach one per operation at registerOp() call sites;
// the registerOp helper installs a per-operation middleware that calls
// auth.Check(session, requirement) before invoking the handler.
type AuthRequirement struct {
	Kind AuthKind
	// BrowserOnly rejects Personal Access Token callers: the route depends on
	// the browser session (its cookie token or session id) or issues browser
	// credentials.
	BrowserOnly bool
}

// View types --------------------------------------------------------------------

// SessionView is the response body of GET /me — the public face of the current session.
type SessionView struct {
	ID       int32  `json:"id"`
	Username string `json:"username"`
	// OIDCSubject is the account's `sub` claim, the identifier downstream
	// applications key the account on. The profile page shows it so a user can
	// quote it to an application's administrator.
	OIDCSubject  string         `json:"oidcSubject"`
	DisplayName  string         `json:"displayName"`
	Role         string         `json:"role"`
	Attributes   map[string]any `json:"attributes,omitempty"`
	AvatarURL    *string        `json:"avatarUrl,omitempty"`
	AvatarSource *string        `json:"avatarSource,omitempty"`
	// Preferences saves the page a GET /me/preferences round trip on load.
	Preferences Preferences `json:"preferences"`
}

// Preferences is the account's own settings document; pkg/preferences owns
// its structure and validation.
type Preferences = preferences.Preferences

// PreferencesPatch is PATCH /me/preferences: only the sections it carries are
// replaced.
type PreferencesPatch = preferences.PreferencesPatch

// AccountIdentityView is the common secret-free projection used by admin and
// self-service identity lists.
type AccountIdentityView struct {
	ID                  int64             `json:"id"`
	ProviderSlug        string            `json:"providerSlug"`
	ProviderDisplayName string            `json:"providerDisplayName"`
	Protocol            string            `json:"protocol"`
	Subject             string            `json:"subject"`
	Email               *string           `json:"email,omitempty"`
	Data                map[string]string `json:"data"`
	LinkedAt            time.Time         `json:"linkedAt"`
}

// AccountView is admin-facing; lastSignInAt is derived from the account's credentials.
type AccountView struct {
	ID                 int32                 `json:"id"`
	OIDCSubject        string                `json:"oidcSubject"`
	Username           string                `json:"username"`
	DisplayName        string                `json:"displayName"`
	PrimaryEmail       *string               `json:"primaryEmail,omitempty"`
	Role               string                `json:"role"`
	Attributes         map[string]any        `json:"attributes,omitempty"`
	Disabled           bool                  `json:"disabled"`
	CreatedAt          time.Time             `json:"createdAt"`
	UpdatedAt          time.Time             `json:"updatedAt"`
	LastSignInAt       *time.Time            `json:"lastSignInAt,omitempty"`
	AvatarURL          *string               `json:"avatarUrl,omitempty"`
	MatchingIdentities []AccountIdentityView `json:"matchingIdentities"`
}

// SessionListItem is a single row in /me/sessions. Token is intentionally
// not exposed — id is an opaque, non-secret handle generated at session
// issuance, safe to round-trip from /me/sessions/revoke.
type SessionListItem struct {
	ID         string    `json:"id"`
	IsCurrent  bool      `json:"isCurrent"`
	IssuedAt   time.Time `json:"issuedAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	LastSeenIP string    `json:"lastSeenIp"`
	UserAgent  string    `json:"userAgent,omitempty"`
}

// SignInLock is one sign-in method of an account locked after repeated
// failed attempts. KnownBrowser is true when the lock applies to one browser
// the account signed in on before, false for the count shared by every other
// browser.
type SignInLock struct {
	Factor         string    `json:"factor" enum:"password,totp,recovery_code"`
	LockedUntil    time.Time `json:"lockedUntil"`
	FailedAttempts int32     `json:"failedAttempts"`
	KnownBrowser   bool      `json:"knownBrowser"`
}

// SignInLocksResponse lists an account's active sign-in locks, latest first.
type SignInLocksResponse struct {
	Items []SignInLock `json:"items"`
}

// CredentialView is shown on /me and on admin views of a specific account.
// CredentialIDSuffix is the last 4 chars of base64url(credential_id), for forensic
// display only; the full credential ID is never returned in API responses.
type CredentialView struct {
	ID                 int32      `json:"id"`
	CredentialIDSuffix string     `json:"credentialIdSuffix"`
	Nickname           *string    `json:"nickname,omitempty"`
	Transports         []string   `json:"transports"`
	BackupState        bool       `json:"backupState"`
	AttestationType    string     `json:"attestationType"`
	CreatedAt          time.Time  `json:"createdAt"`
	LastUsedAt         *time.Time `json:"lastUsedAt,omitempty"`
}

// PersonalAccessTokenApp is one forward-auth application a selected_apps token
// may use.
type PersonalAccessTokenApp struct {
	ClientID    string `json:"clientId"`
	DisplayName string `json:"displayName"`
}

// PersonalAccessTokenView is a row in /me/tokens. No secret. Access is one of
// selected_apps, all_apps, full, sudo; Apps is non-empty only for selected_apps.
type PersonalAccessTokenView struct {
	ID         int32                    `json:"id"`
	Name       string                   `json:"name"`
	TokenHint  string                   `json:"tokenHint"`
	Access     string                   `json:"access" enum:"selected_apps,all_apps,full,sudo"`
	Apps       []PersonalAccessTokenApp `json:"apps"`
	CreatedAt  time.Time                `json:"createdAt"`
	ExpiresAt  *time.Time               `json:"expiresAt,omitempty"`
	LastUsedAt *time.Time               `json:"lastUsedAt,omitempty"`
}

// PersonalAccessTokenCreated reveals the plaintext exactly once.
type PersonalAccessTokenCreated struct {
	Token string                  `json:"token"`
	PAT   PersonalAccessTokenView `json:"pat"`
}

// TokenApp is one application the caller may list on a PAT — the candidate
// list for the PAT create picker.
type TokenApp struct {
	ClientID    string `json:"clientId"`
	DisplayName string `json:"displayName"`
	Kind        string `json:"kind" enum:"oidc,forward_auth"`
}

// EnrollmentTarget is the public-safe identity of the target account for invite/reset.
// Bootstrap intents have no target; the field is omitted in that case.
type EnrollmentTarget struct {
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
}

// EnrollmentPreview is the response of GET /enrollments/{token} — what the
// enroll page needs to render the right form before triggering the ceremony.
type EnrollmentPreview struct {
	Intent    string            `json:"intent"`
	Username  string            `json:"username,omitempty"`
	Target    *EnrollmentTarget `json:"target,omitempty"`
	ExpiresAt time.Time         `json:"expiresAt"`
	// AllowedMethods lists the credential methods this enrollment permits the
	// user to set up: "passkey" and/or "password_totp". Bootstrap (first admin)
	// is passkey-only; every other intent offers both. The enroll page renders
	// its method chooser from this list.
	AllowedMethods []string `json:"allowedMethods"`
	// AtLimit is true when this browser is at its signed-in account cap and
	// the enrollment's account (for a reset) is not one of them, so
	// completing it would be refused with account_limit_reached.
	AtLimit bool `json:"atLimit"`

	// RequireLocalCredential marks an invite that must be completed with a
	// local sign-in method before the account is created
	// (invite.require_local_credential, or the provider having sign-in off).
	RequireLocalCredential bool `json:"requireLocalCredential,omitempty"`
	// VerifiedIdentity is the provider identity snapshot already attached to
	// this invite. Present only when the snapshot's provider is still enabled
	// and not link_only; omitted otherwise.
	VerifiedIdentity *EnrollmentVerifiedIdentity `json:"verifiedIdentity,omitempty"`

	// Invite-only additions (invite intent only):
	// ExpectedUpstreamIdpSlug is the provider this invite is bound to,
	// omitted when the invitee may choose. Providers lists the redeemable
	// providers — the bound one only when bound, otherwise every enabled
	// auto_provision/invite_only IdP; empty when the bound provider itself is
	// link_only or disabled (the invite then cannot be redeemed at all).
	ExpectedUpstreamIdpSlug string               `json:"expectedUpstreamIdpSlug,omitempty"`
	Providers               []FederationProvider `json:"providers,omitempty"`
}

// EnrollmentVerifiedIdentity is the invite's stored identity snapshot for the
// enroll page's "already verified" state.
type EnrollmentVerifiedIdentity struct {
	ProviderSlug        string  `json:"providerSlug"`
	ProviderDisplayName string  `json:"providerDisplayName"`
	DisplayName         string  `json:"displayName"`
	AvatarURL           *string `json:"avatarUrl,omitempty"`
}

// AuthStatus is GET /auth/status — used by the dashboard LoginView to branch
// between the "Sign in with passkey" button and the "Run prohibitorum enroll-admin"
// instruction.
type AuthStatus struct {
	Bootstrapped bool `json:"bootstrapped"`
}

// PublicTOTPConfig contains the non-secret settings the browser needs to build
// an otpauth URI for a client-generated TOTP secret.
type PublicTOTPConfig struct {
	Issuer    string `json:"issuer"`
	Algorithm string `json:"algorithm"`
	Digits    int    `json:"digits"`
	Period    int    `json:"period"`
}

// PublicConfig is the unauthenticated branding payload the SPA loads at boot.
type PublicConfig struct {
	InstanceName  string `json:"instanceName"`
	HasCustomIcon bool   `json:"hasCustomIcon"`
	IconURL       string `json:"iconUrl"`
	IconEtag      string `json:"iconEtag"`
	// MaintenanceMode is the public maintenance flag — the SPA reads it (even
	// pre-login) to render the maintenance screen for non-admins. The notice
	// is one text per UI language (MaintenanceMessages, `{}` when none) plus
	// the fallback language (MaintenanceDefaultLocale); the SPA picks the
	// visitor's UI language, falling back to the default language.
	MaintenanceMode          bool              `json:"maintenanceMode"`
	MaintenanceMessages      map[string]string `json:"maintenanceMessages"`
	MaintenanceDefaultLocale string            `json:"maintenanceDefaultLocale"`
	// LoginAppearance is the sign-in page's background and surface style;
	// LoginImages are the uploaded backgrounds in upload (carousel) order,
	// listed whichever source is selected.
	LoginAppearance LoginAppearance  `json:"loginAppearance"`
	LoginImages     []LoginImage     `json:"loginImages"`
	TOTP            PublicTOTPConfig `json:"totp"`
}

// LoginAppearance is the sign-in page appearance document; pkg/branding owns
// its structure and validation.
type LoginAppearance = branding.Appearance

// LoginImage is one uploaded sign-in background, served verbatim from URL.
type LoginImage struct {
	ID   int64  `json:"id"`
	URL  string `json:"url"`
	Etag string `json:"etag"`
}

// Wallpaper is GET /branding/wallpaper: the pictures behind the sign-in page,
// with their credits. Bing sends today's picture alone; Unsplash and Pixabay
// send the whole cached batch in its order, and the browser shows one at
// random or rotates through them. Bing's and Unsplash's imageUrl points
// straight at their own picture hosts; Pixabay's terms forbid hotlinking, so
// its imageUrl is this site's /branding/wallpaper/images/pixabay/{id}.
type Wallpaper struct {
	Source   string             `json:"source"`
	Pictures []WallpaperPicture `json:"pictures"`
}

// WallpaperPicture is one picture and its credit. Bing fills title, copyright
// and copyrightUrl (omitted when the caption is hidden); Unsplash fills title
// from the photo's description when it has one, and the photographer and
// photo links, which are always shown; Pixabay fills only the photographer
// and the photo page link.
type WallpaperPicture struct {
	ImageURL        string `json:"imageUrl"`
	Title           string `json:"title,omitempty"`
	Copyright       string `json:"copyright,omitempty"`
	CopyrightURL    string `json:"copyrightUrl,omitempty"`
	Photographer    string `json:"photographer,omitempty"`
	PhotographerURL string `json:"photographerUrl,omitempty"`
	PhotoURL        string `json:"photoUrl,omitempty"`
}

// AdminLoginAppearance is GET /admin/settings/login-appearance. Neither key
// itself is ever returned.
type AdminLoginAppearance struct {
	Appearance     LoginAppearance `json:"appearance"`
	HasUnsplashKey bool            `json:"hasUnsplashKey"`
	HasPixabayKey  bool            `json:"hasPixabayKey"`
}

// EnrollmentURLResponse is returned by reissue-enrollment. Reveal-once: the URL
// is never retrievable from any other endpoint after this response.
type EnrollmentURLResponse struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// InvitationResponse is returned by POST /invitations. The account does NOT
// exist yet — it's created when the invitee consumes the enrollment URL.
// The URL also appears in GET /invitations (listInvitations) so admins can
// retrieve it again without reissuing.
type InvitationResponse struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
	Username  *string   `json:"username,omitempty"`
	GroupIDs  []int32   `json:"groupIds"`
	// RequireLocalCredential reports the effective local-credential
	// requirement stored on the invitation (request value, or forced true
	// when the bound provider has sign-in off).
	RequireLocalCredential bool `json:"requireLocalCredential"`
}

// Operations --------------------------------------------------------------------
// Paths are under /api/prohibitorum; the prefix is added by huma at registration time.

var OperationAuthStatus = huma.Operation{
	OperationID: "getAuthStatus",
	Method:      http.MethodGet,
	Path:        "/auth/status",
	Summary:     "Whether at least one non-disabled admin account exists.",
}

var OperationLoginBegin = huma.Operation{
	OperationID: "beginLogin",
	Method:      http.MethodPost,
	Path:        "/auth/login/begin",
	Summary:     "Start a discoverable-credential login ceremony.",
}

var OperationLoginComplete = huma.Operation{
	OperationID: "completeLogin",
	Method:      http.MethodPost,
	Path:        "/auth/login/complete",
	Summary:     "Finish the login ceremony and issue a session.",
}

var OperationLogout = huma.Operation{
	OperationID: "logout",
	Method:      http.MethodPost,
	Path:        "/auth/logout",
	Summary:     "Revoke the current session (idempotent).",
}

var OperationListBrowserAccounts = huma.Operation{
	OperationID: "listBrowserAccounts",
	Method:      http.MethodGet,
	Path:        "/auth/accounts",
	Summary:     "List the accounts signed in on this browser, in sign-in order.",
}

// BrowserAccount is one account signed in on this browser.
type BrowserAccount struct {
	AccountID int32 `json:"accountId"`
	// U is the short account reference a tab's URL carries; 4 hex digits, or
	// 8 when another account here shares the first 4.
	U           string  `json:"u"`
	Username    string  `json:"username"`
	DisplayName string  `json:"displayName"`
	AvatarURL   *string `json:"avatarUrl,omitempty"`
}

// BrowserAccounts is the body of GET /auth/accounts.
type BrowserAccounts struct {
	// Limit is how many accounts one browser can be signed in to at once.
	Limit    int              `json:"limit"`
	Accounts []BrowserAccount `json:"accounts"`
}

var OperationGetMe = huma.Operation{
	OperationID: "getMe",
	Method:      http.MethodGet,
	Path:        "/me",
	Summary:     "Return the authenticated session view.",
}

// MyAvatarView is the response body of GET /me/avatar — every avatar stored for
// the caller and the one in effect.
type MyAvatarView struct {
	// ActiveSource is "user", "upstream:<slug>", or "none" when no avatar is in
	// effect (including an account that never had one).
	ActiveSource string `json:"activeSource"`
	// Sources lists the stored avatars: the upload first, then the upstreams
	// by source key. An upstream that has not supplied a picture is absent.
	Sources []MyAvatarSourceView `json:"sources"`
}

// MyAvatarSourceView is one stored avatar. Source is the key accepted by
// PUT /me/avatar/selection; Label is the upstream's display name and is
// omitted for the upload; URL previews this source.
type MyAvatarSourceView struct {
	Source string `json:"source"`
	Label  string `json:"label,omitempty"`
	URL    string `json:"url"`
}

var OperationGetMyAvatar = huma.Operation{
	OperationID: "getMyAvatar",
	Method:      http.MethodGet,
	Path:        "/me/avatar",
	Summary:     "List the caller's stored avatars and the one in effect.",
}

// MeFactorsView is the response body of GET /me/factors — the caller's
// enrolled sign-in factor status as of the current moment.
type MeFactorsView struct {
	PasswordSet            bool `json:"passwordSet"`
	TOTPEnrolled           bool `json:"totpEnrolled"`
	RecoveryCodesRemaining int  `json:"recoveryCodesRemaining"`
	PasskeyCount           int  `json:"passkeyCount"`
}

var OperationGetMyFactors = huma.Operation{
	OperationID: "getMyFactors",
	Method:      http.MethodGet,
	Path:        "/me/factors",
	Summary:     "Return the caller's enrolled sign-in factor status.",
}

var OperationUpdateMe = huma.Operation{
	OperationID: "updateMe",
	Method:      http.MethodPut,
	Path:        "/me",
	Summary:     "Update the caller's own profile (display name only).",
}

var OperationGetMyPreferences = huma.Operation{
	OperationID: "getMyPreferences",
	Method:      http.MethodGet,
	Path:        "/me/preferences",
	Summary:     "Return the caller's preferences; unset fields are null.",
}

var OperationUpdateMyPreferences = huma.Operation{
	OperationID: "updateMyPreferences",
	Method:      http.MethodPatch,
	Path:        "/me/preferences",
	Summary:     "Replace the preference sections in the body; absent sections are kept.",
}

var OperationListMyCredentials = huma.Operation{
	OperationID: "listMyCredentials",
	Method:      http.MethodGet,
	Path:        "/me/credentials",
	Summary:     "List the caller's registered passkeys.",
}

var OperationAddCredentialBegin = huma.Operation{
	OperationID: "beginAddCredential",
	Method:      http.MethodPost,
	Path:        "/me/credentials/register/begin",
	Summary:     "Start a registration ceremony to add another passkey to the current account.",
}

var OperationAddCredentialComplete = huma.Operation{
	OperationID: "completeAddCredential",
	Method:      http.MethodPost,
	Path:        "/me/credentials/register/complete",
	Summary:     "Finish a passkey-addition ceremony.",
}

var OperationDeleteMyCredential = huma.Operation{
	OperationID: "deleteMyCredential",
	Method:      http.MethodPost,
	Path:        "/me/credentials/delete",
	Summary:     "Remove one of the caller's passkeys (rejected when it would leave zero).",
}

var OperationRenameMyCredential = huma.Operation{
	OperationID: "renameMyCredential",
	Method:      http.MethodPost,
	Path:        "/me/credentials/rename",
	Summary:     "Rename one of the caller's own passkeys.",
}

var OperationListMySessions = huma.Operation{
	OperationID: "listMySessions",
	Method:      http.MethodGet,
	Path:        "/me/sessions",
	Summary:     "List the caller's active sessions across devices.",
}

var OperationRevokeMySession = huma.Operation{
	OperationID: "revokeMySession",
	Method:      http.MethodPost,
	Path:        "/me/sessions/revoke",
	Summary:     "Revoke one of the caller's sessions by id; cannot target the current session.",
}

var OperationRevokeMyOtherSessions = huma.Operation{
	OperationID: "revokeMyOtherSessions",
	Method:      http.MethodPost,
	Path:        "/me/sessions/revoke-others",
	Summary:     "Sign the caller out of every session except the current one.",
}

var OperationListMyTokens = huma.Operation{
	OperationID: "listMyTokens",
	Method:      http.MethodGet,
	Path:        "/me/tokens",
	Summary:     "List the caller's personal access tokens (never returns the secret).",
}

var OperationCreateMyToken = huma.Operation{
	OperationID: "createMyToken",
	Method:      http.MethodPost,
	Path:        "/me/tokens",
	Summary:     "Create a personal access token; the plaintext is revealed once.",
}

var OperationRevokeMyToken = huma.Operation{
	OperationID: "revokeMyToken",
	Method:      http.MethodPost,
	Path:        "/me/tokens/revoke",
	Summary:     "Revoke one of the caller's personal access tokens by id.",
}

var OperationListMyTokenApps = huma.Operation{
	OperationID: "listMyTokenApps",
	Method:      http.MethodGet,
	Path:        "/me/token-apps",
	Summary:     "List the OIDC and forward-auth apps the caller can list on a personal access token.",
}

var OperationPreviewEnrollment = huma.Operation{
	OperationID: "previewEnrollment",
	Method:      http.MethodGet,
	Path:        "/enrollments/{token}",
	Summary:     "Read the metadata of an enrollment token so the UI can render the right form.",
}

var OperationEnrollmentRegisterBegin = huma.Operation{
	OperationID: "beginEnrollmentRegistration",
	Method:      http.MethodPost,
	Path:        "/enrollments/{token}/register/begin",
	Summary:     "Start the registration ceremony driven by an enrollment token.",
}

var OperationEnrollmentRegisterComplete = huma.Operation{
	OperationID: "completeEnrollmentRegistration",
	Method:      http.MethodPost,
	Path:        "/enrollments/{token}/register/complete",
	Summary:     "Finish the enrollment-driven registration ceremony.",
}

var OperationListAccounts = huma.Operation{
	OperationID: "listAccounts",
	Method:      http.MethodGet,
	Path:        "/accounts",
	Summary:     "List all accounts (admin only).",
}

var OperationGetAccount = huma.Operation{
	OperationID: "getAccount",
	Method:      http.MethodGet,
	Path:        "/accounts/{id}",
	Summary:     "Get one account by id (admin only).",
}

var OperationListAccountIdentities = huma.Operation{
	OperationID: "listAccountIdentities",
	Method:      http.MethodGet,
	Path:        "/accounts/{id}/identities",
	Summary:     "List an account's linked upstream identities (admin only).",
}

var OperationUpdateAccount = huma.Operation{
	OperationID: "updateAccount",
	Method:      http.MethodPut,
	Path:        "/accounts/{id}",
	Summary:     "Update display name, role, attributes, or disabled flag on an account.",
}

var OperationDeleteAccount = huma.Operation{
	OperationID: "deleteAccount",
	Method:      http.MethodPost,
	Path:        "/accounts/delete",
	Summary:     "Hard-delete an account.",
}

var OperationListAccountCredentials = huma.Operation{
	OperationID: "listAccountCredentials",
	Method:      http.MethodGet,
	Path:        "/accounts/{id}/credentials",
	Summary:     "List an account's WebAuthn credentials (admin only).",
}

var OperationListAccountSessions = huma.Operation{
	OperationID: "listAccountSessions",
	Method:      http.MethodGet,
	Path:        "/accounts/{id}/sessions",
	Summary:     "List an account's active sessions (admin only).",
}

var OperationListAccountTokens = huma.Operation{
	OperationID: "listAccountTokens",
	Method:      http.MethodGet,
	Path:        "/accounts/{id}/tokens",
	Summary:     "List an account's personal access tokens (admin only).",
}

var OperationRevokeAccountSessions = huma.Operation{
	OperationID: "revokeAccountSessions",
	Method:      http.MethodPost,
	Path:        "/accounts/revoke-sessions",
	Summary:     "Kick all active sessions for an account.",
}

var OperationListAccountSignInLocks = huma.Operation{
	OperationID: "listAccountSignInLocks",
	Method:      http.MethodGet,
	Path:        "/accounts/{id}/sign-in-locks",
	Summary:     "List the account's sign-in methods locked after repeated failed attempts (admin only).",
}

var OperationClearAccountSignInLocks = huma.Operation{
	OperationID: "clearAccountSignInLocks",
	Method:      http.MethodPost,
	Path:        "/accounts/sign-in-locks/clear",
	Summary:     "Unlock every sign-in method of an account and reset its failed-attempt counts.",
}

var OperationReissueEnrollment = huma.Operation{
	OperationID: "reissueEnrollment",
	Method:      http.MethodPost,
	Path:        "/accounts/reissue-enrollment",
	Summary:     "Issue a reset-intent enrollment URL for an account; reveal-once.",
}

var OperationCreateInvitation = huma.Operation{
	OperationID: "createInvitation",
	Method:      http.MethodPost,
	Path:        "/invitations",
	Summary:     "Create an invite-intent enrollment URL. The new account is created when the invitee consumes the URL.",
}

// InvitationView is the server-side projection of a pending enrollment row,
// including the URL so admin clients don't have to reconstruct it.
type InvitationView struct {
	// Token and URL are omitted from a list read of an admin invitation made
	// outside the caller's sudo window: the link enrolls an admin (PHB-204).
	Token                   string                `json:"token,omitempty"`
	URL                     string                `json:"url,omitempty"`
	Role                    string                `json:"role"`
	Attributes              map[string]any        `json:"attributes,omitempty"`
	ExpectedUpstreamIdpSlug *string               `json:"expectedUpstreamIdpSlug,omitempty"`
	RequireLocalCredential  bool                  `json:"requireLocalCredential"`
	Username                *string               `json:"username,omitempty"`
	GroupIDs                []int32               `json:"groupIds"`
	Groups                  []InvitationGroupView `json:"groups"`
	CreatedAt               time.Time             `json:"createdAt"`
	ExpiresAt               time.Time             `json:"expiresAt"`
}

// InvitationGroupView is the current public-safe summary of a group saved on
// an invitation. GroupIDs remains authoritative when a saved group is gone.
type InvitationGroupView struct {
	ID          int32  `json:"id"`
	Slug        string `json:"slug"`
	DisplayName string `json:"displayName"`
}

var OperationListInvitations = huma.Operation{
	OperationID: "listInvitations",
	Method:      http.MethodGet,
	Path:        "/invitations",
	Summary:     "List outstanding (unconsumed, unexpired) invitations.",
}

var OperationRevokeInvitation = huma.Operation{
	OperationID: "revokeInvitation",
	Method:      http.MethodPost,
	Path:        "/invitations/revoke",
	Summary:     "Revoke a pending invitation by token.",
}

// ConsentContext is GET /api/prohibitorum/consent — the data the consent UI
// needs to render. Scope *descriptions* are owned by the frontend i18n layer.
type ConsentContext struct {
	Client  ConsentClient `json:"client"`
	Account ConsentUser   `json:"account"`
	Scopes  []string      `json:"scopes"`
	// AlreadyGranted is the subset of Scopes the account has previously consented
	// to (so the UI can mark the NEW scopes on an incremental re-consent). Empty
	// on a first-time consent.
	AlreadyGranted []string `json:"alreadyGranted,omitempty"`
	// Providers names the provider of each identity:<slug> scope in Scopes
	// (slug → display name). A slug with no provider is left out.
	Providers map[string]string `json:"providers,omitempty"`
}

// RequireIdentityRequest is GET /api/prohibitorum/require-identity/{ticket}:
// an application's request for an identity from one of its listed providers,
// as the in-between page shows it.
type RequireIdentityRequest struct {
	Client      RequireIdentityClient `json:"client"`
	RedirectURI string                `json:"redirectUri"`
	// EntryURL is the request's own address, to come back to after signing in
	// as another account.
	EntryURL string `json:"entryUrl"`
	// Mismatch: the application's ID token names another account than the one
	// signed in.
	Mismatch bool `json:"mismatch"`
	// LoginHint is the username of the account the application's ID token
	// names, when it could be found, for the sign-in page that "use another
	// account" opens with EntryURL as its return address.
	LoginHint string `json:"loginHint,omitempty"`
	// Satisfied: the account already holds an identity at one of the providers.
	Satisfied bool                      `json:"satisfied"`
	Providers []RequireIdentityProvider `json:"providers"`
}

type RequireIdentityClient struct {
	DisplayName string `json:"displayName"`
	IconURL     string `json:"iconUrl,omitempty"`
	// Host is the host of the request's redirect_uri.
	Host string `json:"host,omitempty"`
}

type RequireIdentityProvider struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"displayName"`
	IconURL     string `json:"iconUrl,omitempty"`
}

type ConsentClient struct {
	ClientID    string `json:"clientId"`
	DisplayName string `json:"displayName"`
	LogoURI     string `json:"logoUri,omitempty"`
	PolicyURI   string `json:"policyUri,omitempty"`
	TosURI      string `json:"tosUri,omitempty"`
	// Host is the host of the request's redirect_uri, where the reader goes
	// back to.
	Host string `json:"host,omitempty"`
}

type ConsentUser struct {
	DisplayName string  `json:"displayName"`
	AvatarURL   *string `json:"avatarUrl,omitempty"`
}

// ConsentDecision is the POST body. Decision is "approve" or "deny".
type ConsentDecision struct {
	Ticket   string `json:"ticket"`
	Decision string `json:"decision"`
}

// ConsentResult tells the SPA where to navigate next.
type ConsentResult struct {
	Redirect string `json:"redirect"`
}

// LoginResult tells the SPA where to navigate after a successful login.
type LoginResult struct {
	Redirect string `json:"redirect"`
	// Account is the account just signed in, so the dashboard can record its
	// `u` for later pre-fill and open its tab.
	Account *SignedInAccount `json:"account,omitempty"`
}

// SignedInAccount names an account signed in on this browser: its ID and the
// short reference `u` a tab's URL carries for it.
type SignedInAccount struct {
	AccountID int32  `json:"accountId"`
	U         string `json:"u"`
}

// FederationProvider is one entry in GET /api/prohibitorum/auth/federation.
type FederationProvider struct {
	Slug        string  `json:"slug"`
	DisplayName string  `json:"displayName"`
	Protocol    string  `json:"protocol"`
	IconURL     *string `json:"iconUrl,omitempty"`
	// AllowSignIn is false when this provider cannot back a login button. The
	// login page filters on it; "linked identities" still lists the provider.
	AllowSignIn bool `json:"allowSignIn"`
}

// FederationConfirmView is the /welcome confirmation-step projection returned by
// GET /api/prohibitorum/auth/federation/-/confirm. It surfaces the pending
// identity (resolved via a single-use, browser-bound confirmation grant) so the
// user can confirm or decline a first-time federated sign-in. AvatarURL is the
// account's active avatar, which the sign-in already fetched; nil when there is
// none.
type FederationConfirmView struct {
	IDPDisplayName string  `json:"idpDisplayName"`
	DisplayName    string  `json:"displayName"`
	Username       string  `json:"username"`
	Email          string  `json:"email"`
	AvatarURL      *string `json:"avatarUrl,omitempty"`
	// Application is the application the sign-in continues to, when the
	// grant's return_to names one.
	Application *LoginApplicationView `json:"application,omitempty"`
	// ReturnTo is where the sign-in continues: the path "This isn't me" hands
	// back to the sign-in page so the application is not lost.
	ReturnTo string `json:"returnTo"`
}

// LoginApplicationView is the registered application a sign-in continues to,
// as the public pages draw it: its label, the host the user returns to, and
// its uploaded icon.
type LoginApplicationView struct {
	Label   string  `json:"label"`
	Host    string  `json:"host,omitempty"`
	IconURL *string `json:"iconUrl,omitempty"`
}

// SigningKeyView is the admin-facing projection of a signing_key row.
// Private key material is NEVER included — only the public JWK and lifecycle
// timestamps are returned to callers.
type SigningKeyView struct {
	Kid              string         `json:"kid"`
	Algorithm        string         `json:"algorithm"`
	Use              string         `json:"use"`
	Status           string         `json:"status"`
	PublicJWK        map[string]any `json:"publicJwk"`
	ActivatedAt      *time.Time     `json:"activatedAt,omitempty"`
	DecommissionedAt *time.Time     `json:"decommissionedAt,omitempty"`
	RetireAfter      *time.Time     `json:"retireAfter,omitempty"`
}

var OperationListSigningKeys = huma.Operation{
	OperationID: "listSigningKeys",
	Method:      http.MethodGet,
	Path:        "/signing-keys",
	Summary:     "List signing keys with lifecycle status (admin only). Private material is never returned.",
}

// OIDCApplicationView is the admin-facing projection of an oidc_client row.
// client_secret_hash is NEVER included — only the public configuration fields
// are returned to callers.
type OIDCApplicationView struct {
	ClientID               string   `json:"clientId"`
	DisplayName            string   `json:"displayName"`
	IconURL                *string  `json:"iconUrl,omitempty"`
	LaunchURL              *string  `json:"launchUrl,omitempty"`
	RedirectURIs           []string `json:"redirectUris"`
	PostLogoutRedirectURIs []string `json:"postLogoutRedirectUris"`
	AllowedScopes          []string `json:"allowedScopes"`
	// ClientAuthMethod is `client_secret` for confidential clients (either
	// credential channel is accepted) or `none` for public PKCE clients.
	ClientAuthMethod string `json:"clientAuthMethod"`
	// RequirePkce is always true for public clients: PKCE is their only
	// protection of the authorization code. Confidential clients default to
	// true; an operator may relax it per client.
	RequirePkce      bool              `json:"requirePkce"`
	RequireConsent   bool              `json:"requireConsent"`
	Disabled         bool              `json:"disabled"`
	AccessRestricted bool              `json:"accessRestricted"`
	SubjectSource    string            `json:"subjectSource"`
	ClaimAliases     map[string]string `json:"claimAliases"`
	CreatedAt        time.Time         `json:"createdAt"`
}

var OperationListOIDCApplications = huma.Operation{
	OperationID: "listOIDCApplications",
	Method:      http.MethodGet,
	Path:        "/oidc-applications",
	Summary:     "List OIDC applications visible to the current account. Secret material is never returned.",
}

var OperationGetOIDCApplication = huma.Operation{
	OperationID: "getOIDCApplication",
	Method:      http.MethodGet,
	Path:        "/oidc-applications/{clientId}",
	Summary:     "Get one OIDC application managed by the current account. Secret material is never returned.",
}

// ForwardAuthAppView is the admin-facing projection of a forward-auth
// application (an oidc_client with forward_auth_enabled=true). Forward-auth
// clients are public (PKCE) and carry no secret, so there is no secret material
// to leak.
type ForwardAuthAppView struct {
	ClientID         string    `json:"clientId"`
	DisplayName      string    `json:"displayName"`
	IconURL          *string   `json:"iconUrl,omitempty"`
	ForwardAuthHost  string    `json:"forwardAuthHost"`
	AccessRestricted bool      `json:"accessRestricted"`
	Disabled         bool      `json:"disabled"`
	RemoteUserSource string    `json:"remoteUserSource"`
	CreatedAt        time.Time `json:"createdAt"`
}

var OperationListForwardAuthApps = huma.Operation{
	OperationID: "listForwardAuthApps",
	Method:      http.MethodGet,
	Path:        "/forward-auth-apps",
	Summary:     "List forward-auth applications visible to the current account.",
}

var OperationGetForwardAuthApp = huma.Operation{
	OperationID: "getForwardAuthApp",
	Method:      http.MethodGet,
	Path:        "/forward-auth-apps/{clientId}",
	Summary:     "Get one forward-auth application managed by the current account.",
}

// SAMLACSView is the wire representation of a single AssertionConsumerService
// endpoint registered for a SAML SP.
type SAMLACSView struct {
	Binding   string `json:"binding"`
	Location  string `json:"location"`
	Index     int32  `json:"index"`
	IsDefault bool   `json:"isDefault"`
}

// SAMLKeyView is the wire representation of a signing/encryption key
// certificate registered for a SAML SP. Raw PEM is not returned — callers
// receive a fingerprint-suitable summary (notAfter and use) only.
type SAMLKeyView struct {
	Use      string     `json:"use"`
	NotAfter *time.Time `json:"notAfter,omitempty"`
}

// SAMLApplicationView is the admin-facing projection of a saml_sp row plus its
// associated ACS endpoints and key summaries. Raw certificate material (PEM)
// is never returned — SAMLKeyView carries only the lifecycle fields.
type SAMLApplicationView struct {
	ID                        int64           `json:"id"`
	EntityID                  string          `json:"entityId"`
	DisplayName               string          `json:"displayName"`
	IconURL                   *string         `json:"iconUrl,omitempty"`
	Kind                      string          `json:"kind,omitempty"`
	NameIDFormat              string          `json:"nameIdFormat"`
	AttributeMap              json.RawMessage `json:"attributeMap"`
	RequireSignedAuthnRequest bool            `json:"requireSignedAuthnRequest"`
	AllowIdpInitiated         bool            `json:"allowIdpInitiated"`
	Disabled                  bool            `json:"disabled"`
	AccessRestricted          bool            `json:"accessRestricted"`
	SessionLifetimeSecs       *int64          `json:"sessionLifetimeSecs,omitempty"`
	ACS                       []SAMLACSView   `json:"acs"`
	Keys                      []SAMLKeyView   `json:"keys"`
	CreatedAt                 time.Time       `json:"createdAt"`
}

type IdentitySearchFieldView struct {
	Key       string   `json:"key"`
	Operators []string `json:"operators"`
}

// IdentityProviderView is the secret-free admin projection of an upstream
// identity provider and its registered definition.
type IdentityProviderView struct {
	Slug        string  `json:"slug"`
	DisplayName string  `json:"displayName"`
	Protocol    string  `json:"protocol"`
	IconURL     *string `json:"iconUrl,omitempty"`
	Mode        string  `json:"mode"`
	// AllowSignIn is false when the provider only verifies identities
	// (invites, account linking) and never backs a sign-in button.
	AllowSignIn       bool                      `json:"allowSignIn"`
	Config            json.RawMessage           `json:"config"`
	Disabled          bool                      `json:"disabled"`
	SecretConfigured  bool                      `json:"secretConfigured"`
	SecretStatus      string                    `json:"secretStatus"`
	SecretValidatedAt *time.Time                `json:"secretValidatedAt"`
	Ready             bool                      `json:"ready"`
	SupportsOperator  bool                      `json:"supportsOperator"`
	SearchFields      []IdentitySearchFieldView `json:"searchFields"`
	CreatedAt         time.Time                 `json:"createdAt"`
	// LinkedAccountCount is the number of distinct accounts holding an identity
	// from this provider. Always set: the single-provider read sets it for the
	// delete confirmation, and the list sets it on every row for its account
	// column, using one batched count for the whole page. A provider with no
	// linked accounts reports 0 rather than omitting the field.
	LinkedAccountCount *int32 `json:"linkedAccountCount,omitempty"`
	// PendingInvitationCount is the number of unconsumed, unexpired
	// invitations whose verified identity came from this provider; deleting
	// the provider deletes them with it. Always set, 0 included, so the delete
	// confirmation can state the consequence precisely.
	PendingInvitationCount *int32 `json:"pendingInvitationCount"`
}

var OperationListIdentityProviders = huma.Operation{
	OperationID: "listIdentityProviders",
	Method:      http.MethodGet,
	Path:        "/identity-providers",
	Summary:     "List all identity providers including disabled (admin only). Secret material is never returned.",
}

var OperationGetIdentityProvider = huma.Operation{
	OperationID: "getIdentityProvider",
	Method:      http.MethodGet,
	Path:        "/identity-providers/{slug}",
	Summary:     "Get one identity provider by slug including disabled (admin only). Secret material is never returned.",
}

var OperationListSAMLApplications = huma.Operation{
	OperationID: "listSAMLApplications",
	Method:      http.MethodGet,
	Path:        "/saml-applications",
	Summary:     "List SAML applications visible to the current account. Certificate PEM is never returned.",
}

var OperationGetSAMLApplication = huma.Operation{
	OperationID: "getSAMLApplication",
	Method:      http.MethodGet,
	Path:        "/saml-applications/{id}",
	Summary:     "Get one SAML application managed by the current account.",
}

// AuditEventView is the admin-facing projection of a credential_event row.
// The detail column is passed through as-is from the emitting mutation handler;
// this viewer does NOT redact — redaction is a write-site invariant enforced by
// the handlers that call audit.Writer.Record (Tasks 3-6). The credential_event
// table has no column that carries private key material, client secrets, tokens,
// or auth codes — those are design-level invariants of the schema.
type AuditEventView struct {
	ID        int64     `json:"id"`
	At        time.Time `json:"at"`
	AccountID *int32    `json:"accountId,omitempty"`
	// AccountUsername is the username of the account the event belongs to,
	// omitted when the event has no account or the account was deleted.
	AccountUsername string         `json:"accountUsername,omitempty"`
	Factor          string         `json:"factor"`
	Event           string         `json:"event"`
	IP              string         `json:"ip,omitempty"`
	UserAgent       string         `json:"userAgent,omitempty"`
	Detail          map[string]any `json:"detail,omitempty"`
}

var OperationListAuditEvents = huma.Operation{
	OperationID: "listAuditEvents",
	Method:      http.MethodGet,
	Path:        "/audit-events",
	Summary:     "List credential/admin audit events, newest first, with filters and keyset pagination (admin only).",
}
