package authn

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"prohibitorum/pkg/weberr"
)

// init registers every AuthError code with the weberr registry so that the
// public-error envelope ({code, details?, requestId}) can validate detail keys
// and look up HTTP status / diagnostic metadata. Codes here must match the
// Code field in the constructors below — the registry is the single source of
// truth for what may appear in a public response.
func init() {
	defs := []weberr.Definition{
		{Code: "no_session", Status: http.StatusUnauthorized, LocaleKey: "errors.no_session", DiagnosticKind: "auth", Recovery: "reauth"},
		{Code: "account_not_signed_in", Status: http.StatusUnauthorized, LocaleKey: "errors.account_not_signed_in", DiagnosticKind: "auth", Recovery: "reauth"},
		{Code: "account_limit_reached", Status: http.StatusConflict, LocaleKey: "errors.account_limit_reached", DiagnosticKind: "policy"},
		{Code: "account_chooser_expired", Status: http.StatusNotFound, LocaleKey: "errors.account_chooser_expired", DiagnosticKind: "validation"},
		{Code: "app_access_denied", Status: http.StatusForbidden, LocaleKey: "errors.app_access_denied", DiagnosticKind: "policy"},
		{Code: "not_admin", Status: http.StatusForbidden, LocaleKey: "errors.not_admin", DiagnosticKind: "auth"},
		{Code: "permission_denied", Status: http.StatusForbidden, LocaleKey: "errors.permission_denied", DiagnosticKind: "auth"},
		{Code: "account_disabled", Status: http.StatusForbidden, LocaleKey: "errors.account_disabled", DiagnosticKind: "auth"},
		{Code: "last_admin", Status: http.StatusConflict, LocaleKey: "errors.last_admin", DiagnosticKind: "policy"},
		{Code: "admin_cannot_be_disabled", Status: http.StatusConflict, LocaleKey: "errors.admin_cannot_be_disabled", DiagnosticKind: "policy"},
		{Code: "cannot_delete_self", Status: http.StatusConflict, LocaleKey: "errors.cannot_delete_self", DiagnosticKind: "policy"},
		{Code: "username_taken", Status: http.StatusConflict, LocaleKey: "errors.username_taken", DiagnosticKind: "validation"},
		{Code: "enrollment_expired", Status: http.StatusGone, LocaleKey: "errors.enrollment_expired", DiagnosticKind: "enrollment"},
		{Code: "enrollment_consumed", Status: http.StatusGone, LocaleKey: "errors.enrollment_consumed", DiagnosticKind: "enrollment"},
		{Code: "enrollment_federation_required", Status: http.StatusBadRequest, LocaleKey: "errors.enrollment_federation_required", DiagnosticKind: "enrollment", DetailKeys: map[string]struct{}{"federation": {}, "federationName": {}}},
		{Code: "enrollment_method_not_allowed", Status: http.StatusBadRequest, LocaleKey: "errors.enrollment_method_not_allowed", DiagnosticKind: "enrollment"},
		{Code: "bad_request", Status: http.StatusBadRequest, LocaleKey: "errors.bad_request", DiagnosticKind: "validation"},
		{Code: "invalid_consent_ticket", Status: http.StatusBadRequest, LocaleKey: "errors.invalid_consent_ticket", DiagnosticKind: "validation"},
		{Code: "require_identity_invalid_client", Status: http.StatusBadRequest, LocaleKey: "errors.require_identity_invalid_client", DiagnosticKind: "validation"},
		{Code: "require_identity_invalid_redirect_uri", Status: http.StatusBadRequest, LocaleKey: "errors.require_identity_invalid_redirect_uri", DiagnosticKind: "validation"},
		{Code: "require_identity_invalid_providers", Status: http.StatusBadRequest, LocaleKey: "errors.require_identity_invalid_providers", DiagnosticKind: "validation"},
		{Code: "require_identity_invalid_id_token", Status: http.StatusBadRequest, LocaleKey: "errors.require_identity_invalid_id_token", DiagnosticKind: "validation"},
		{Code: "require_identity_ticket_expired", Status: http.StatusGone, LocaleKey: "errors.require_identity_ticket_expired", DiagnosticKind: "validation"},
		{Code: "invalid_role", Status: http.StatusBadRequest, LocaleKey: "errors.invalid_role", DiagnosticKind: "validation", DetailKeys: map[string]struct{}{"allowed": {}}},
		{Code: "invalid_manager_role", Status: http.StatusBadRequest, LocaleKey: "errors.invalid_manager_role", DiagnosticKind: "validation"},
		{Code: "invalid_username", Status: http.StatusBadRequest, LocaleKey: "errors.invalid_username", DiagnosticKind: "validation"},
		{Code: "invalid_nickname", Status: http.StatusBadRequest, LocaleKey: "errors.invalid_nickname", DiagnosticKind: "validation"},
		{Code: "invalid_display_name", Status: http.StatusBadRequest, LocaleKey: "errors.invalid_display_name", DiagnosticKind: "validation"},
		{Code: "username_immutable", Status: http.StatusBadRequest, LocaleKey: "errors.username_immutable", DiagnosticKind: "validation"},
		{Code: "last_passkey", Status: http.StatusBadRequest, LocaleKey: "errors.last_passkey", DiagnosticKind: "policy"},
		{Code: "would_remove_last_factor", Status: http.StatusConflict, LocaleKey: "errors.would_remove_last_factor", DiagnosticKind: "policy"},
		{Code: "login_credential_unknown", Status: http.StatusUnauthorized, LocaleKey: "errors.login_credential_unknown", DiagnosticKind: "auth"},
		{Code: "login_verification_failed", Status: http.StatusUnauthorized, LocaleKey: "errors.login_verification_failed", DiagnosticKind: "auth"},
		{Code: "ceremony_expired", Status: http.StatusBadRequest, LocaleKey: "errors.ceremony_expired", DiagnosticKind: "ceremony", Retryable: true, Recovery: "retry"},
		{Code: "ceremony_missing", Status: http.StatusBadRequest, LocaleKey: "errors.ceremony_missing", DiagnosticKind: "ceremony"},
		{Code: "ceremony_state_invalid", Status: http.StatusInternalServerError, LocaleKey: "errors.ceremony_state_invalid", DiagnosticKind: "ceremony"},
		{Code: "credential_already_registered", Status: http.StatusConflict, LocaleKey: "errors.credential_already_registered", DiagnosticKind: "ceremony"},
		{Code: "registration_failed", Status: http.StatusBadRequest, LocaleKey: "errors.registration_failed", DiagnosticKind: "ceremony"},
		{Code: "login_failed", Status: http.StatusUnauthorized, LocaleKey: "errors.login_failed", DiagnosticKind: "auth", Retryable: true, Recovery: "retry"},
		{Code: "bad_credentials", Status: http.StatusUnauthorized, LocaleKey: "errors.bad_credentials", DiagnosticKind: "auth"},
		{Code: "partial_session_invalid", Status: http.StatusUnauthorized, LocaleKey: "errors.partial_session_invalid", DiagnosticKind: "auth", Recovery: "reauth"},
		{Code: "recovery_session_invalid", Status: http.StatusUnauthorized, LocaleKey: "errors.recovery_session_invalid", DiagnosticKind: "auth", Recovery: "reauth"},
		{Code: "account_not_found", Status: http.StatusNotFound, LocaleKey: "errors.account_not_found", DiagnosticKind: "resource"},
		{Code: "credential_not_found", Status: http.StatusNotFound, LocaleKey: "errors.credential_not_found", DiagnosticKind: "resource"},
		{Code: "diagnostic_not_found", Status: http.StatusNotFound, LocaleKey: "errors.diagnostic_not_found", DiagnosticKind: "resource"},
		{Code: "invitation_not_found", Status: http.StatusNotFound, LocaleKey: "errors.invitation_not_found", DiagnosticKind: "resource"},
		{Code: "invitation_groups_unavailable", Status: http.StatusConflict, LocaleKey: "errors.invitation_groups_unavailable", DiagnosticKind: "enrollment", DetailKeys: map[string]struct{}{"groupIds": {}}},
		{Code: "not_bootstrapped", Status: http.StatusServiceUnavailable, LocaleKey: "errors.not_bootstrapped", DiagnosticKind: "system"},
		{Code: "maintenance_mode", Status: http.StatusServiceUnavailable, LocaleKey: "errors.maintenance_mode", DiagnosticKind: "system", Retryable: true, Recovery: "retry"},
		{Code: "maintenance_default_notice_required", Status: http.StatusBadRequest, LocaleKey: "errors.maintenance_default_notice_required", DiagnosticKind: "validation", Recovery: "fix_input"},
		{Code: "pairing_not_found", Status: http.StatusNotFound, LocaleKey: "errors.pairing_not_found", DiagnosticKind: "pairing"},
		{Code: "pairing_state", Status: http.StatusConflict, LocaleKey: "errors.pairing_state", DiagnosticKind: "pairing"},
		{Code: "pairing_expired", Status: http.StatusGone, LocaleKey: "errors.pairing_expired", DiagnosticKind: "pairing"},
		{Code: "pairing_not_approved", Status: http.StatusPreconditionRequired, LocaleKey: "errors.pairing_not_approved", DiagnosticKind: "pairing"},
		{Code: "rate_limited", Status: http.StatusTooManyRequests, LocaleKey: "errors.rate_limited", DiagnosticKind: "throttle", Retryable: true, Recovery: "retry", DetailKeys: map[string]struct{}{"retryAfterSeconds": {}}},
		{Code: "factor_locked", Status: http.StatusTooManyRequests, LocaleKey: "errors.factor_locked", DiagnosticKind: "throttle", Retryable: true, Recovery: "retry", DetailKeys: map[string]struct{}{"retryAfterSeconds": {}}},
		{Code: "pat_invalid", Status: http.StatusUnauthorized, LocaleKey: "errors.pat_invalid", DiagnosticKind: "auth"},
		{Code: "pat_api_not_allowed", Status: http.StatusForbidden, LocaleKey: "errors.pat_api_not_allowed", DiagnosticKind: "auth"},
		{Code: "cross_origin_request", Status: http.StatusForbidden, LocaleKey: "errors.cross_origin_request", DiagnosticKind: "auth"},
		{Code: "pat_browser_session_required", Status: http.StatusForbidden, LocaleKey: "errors.pat_browser_session_required", DiagnosticKind: "auth"},
		{Code: "sudo_required", Status: http.StatusUnauthorized, LocaleKey: "errors.sudo_required", DiagnosticKind: "auth", Recovery: "reauth"},
		{Code: "sudo_method_unavailable", Status: http.StatusBadRequest, LocaleKey: "errors.sudo_method_unavailable", DiagnosticKind: "auth"},
		{Code: "session_not_found", Status: http.StatusNotFound, LocaleKey: "errors.session_not_found", DiagnosticKind: "resource"},
		{Code: "cannot_revoke_current_session", Status: http.StatusConflict, LocaleKey: "errors.cannot_revoke_current_session", DiagnosticKind: "policy"},
		{Code: "email_not_verified", Status: http.StatusForbidden, LocaleKey: "errors.email_not_verified", DiagnosticKind: "federation", DetailKeys: map[string]struct{}{"federation": {}, "federationName": {}}},
		{Code: "username_collision", Status: http.StatusForbidden, LocaleKey: "errors.username_collision", DiagnosticKind: "federation"},
		{Code: "invite_required", Status: http.StatusForbidden, LocaleKey: "errors.invite_required", DiagnosticKind: "federation", DetailKeys: map[string]struct{}{"federation": {}, "federationName": {}}},
		{Code: "link_required", Status: http.StatusForbidden, LocaleKey: "errors.link_required", DiagnosticKind: "federation", DetailKeys: map[string]struct{}{"federation": {}, "federationName": {}}},
		{Code: "federation_sign_in_disabled", Status: http.StatusForbidden, LocaleKey: "errors.federation_sign_in_disabled", DiagnosticKind: "federation", DetailKeys: map[string]struct{}{"federation": {}, "federationName": {}}},
		{Code: "federation_state_invalid", Status: http.StatusUnauthorized, LocaleKey: "errors.federation_state_invalid", DiagnosticKind: "federation", Recovery: "retry"},
		{Code: "last_sign_in_method", Status: http.StatusBadRequest, LocaleKey: "errors.last_sign_in_method", DiagnosticKind: "policy"},
		{Code: "invalid_return_to", Status: http.StatusBadRequest, LocaleKey: "errors.invalid_return_to", DiagnosticKind: "validation"},
		{Code: "upstream_error", Status: http.StatusBadRequest, LocaleKey: "errors.upstream_error", DiagnosticKind: "federation", DetailKeys: map[string]struct{}{"upstreamCode": {}, "federation": {}, "federationName": {}}},
		{Code: "active_key_no_replacement", Status: http.StatusConflict, LocaleKey: "errors.active_key_no_replacement", DiagnosticKind: "policy"},
		{Code: "client_not_found", Status: http.StatusNotFound, LocaleKey: "errors.client_not_found", DiagnosticKind: "resource"},
		{Code: "upstream_idp_not_found", Status: http.StatusNotFound, LocaleKey: "errors.upstream_idp_not_found", DiagnosticKind: "resource"},
		{Code: "provider_not_ready", Status: http.StatusServiceUnavailable, LocaleKey: "errors.provider_not_ready", DiagnosticKind: "federation", DetailKeys: map[string]struct{}{"federation": {}, "federationName": {}}},
		{Code: "vrchat_operator_credentials_invalid", Status: http.StatusUnprocessableEntity, LocaleKey: "errors.vrchat_operator_credentials_invalid", DiagnosticKind: "federation"},
		{Code: "vrchat_operator_challenge_invalid", Status: http.StatusGone, LocaleKey: "errors.vrchat_operator_challenge_invalid", DiagnosticKind: "federation"},
		{Code: "vrchat_operator_code_invalid", Status: http.StatusUnprocessableEntity, LocaleKey: "errors.vrchat_operator_code_invalid", DiagnosticKind: "federation", Retryable: true, Recovery: "retry"},
		{Code: "upstream_rate_limited", Status: http.StatusTooManyRequests, LocaleKey: "errors.upstream_rate_limited", DiagnosticKind: "federation", Retryable: true, Recovery: "retry", DetailKeys: map[string]struct{}{"federation": {}, "federationName": {}}},
		{Code: "upstream_temporarily_unavailable", Status: http.StatusServiceUnavailable, LocaleKey: "errors.upstream_temporarily_unavailable", DiagnosticKind: "federation", Retryable: true, Recovery: "retry", DetailKeys: map[string]struct{}{"federation": {}, "federationName": {}}},
		{Code: "vrchat_identity_invalid", Status: http.StatusBadRequest, LocaleKey: "errors.vrchat_identity_invalid", DiagnosticKind: "federation", Recovery: "fix_input"},
		{Code: "vrchat_proof_missing", Status: http.StatusConflict, LocaleKey: "errors.vrchat_proof_missing", DiagnosticKind: "federation", Retryable: true, Recovery: "retry"},
		{Code: "local_username_required", Status: http.StatusConflict, LocaleKey: "errors.local_username_required", DiagnosticKind: "federation", Retryable: true, Recovery: "fix_input"},
		{Code: "federation_action_invalid", Status: http.StatusConflict, LocaleKey: "errors.federation_action_invalid", DiagnosticKind: "federation", Retryable: true, Recovery: "retry"},
		{Code: "federation_identity_conflict", Status: http.StatusConflict, LocaleKey: "errors.federation_identity_conflict", DiagnosticKind: "federation", DetailKeys: map[string]struct{}{"federation": {}, "federationName": {}}},
		{Code: "federation_invite_provider_mismatch", Status: http.StatusConflict, LocaleKey: "errors.federation_invite_provider_mismatch", DiagnosticKind: "federation", DetailKeys: map[string]struct{}{"federation": {}, "federationName": {}}},
		{Code: "upstream_idp_link_only", Status: http.StatusBadRequest, LocaleKey: "errors.upstream_idp_link_only", DiagnosticKind: "federation", DetailKeys: map[string]struct{}{"expectedUpstreamIdpSlug": {}}},
		{Code: "oidc_client_already_exists", Status: http.StatusConflict, LocaleKey: "errors.oidc_client_already_exists", DiagnosticKind: "validation"},
		{Code: "invalid_redirect_uri", Status: http.StatusBadRequest, LocaleKey: "errors.invalid_redirect_uri", DiagnosticKind: "validation"},
		{Code: "forward_auth_host_taken", Status: http.StatusConflict, LocaleKey: "errors.forward_auth_host_taken", DiagnosticKind: "validation"},
		{Code: "invalid_forward_auth_host", Status: http.StatusBadRequest, LocaleKey: "errors.invalid_forward_auth_host", DiagnosticKind: "validation"},
		{Code: "upstream_idp_already_exists", Status: http.StatusConflict, LocaleKey: "errors.upstream_idp_already_exists", DiagnosticKind: "validation"},
		{Code: "saml_application_already_exists", Status: http.StatusConflict, LocaleKey: "errors.saml_application_already_exists", DiagnosticKind: "validation"},
		{Code: "group_not_found", Status: http.StatusNotFound, LocaleKey: "errors.group_not_found", DiagnosticKind: "resource"},
		{Code: "group_in_use", Status: http.StatusConflict, LocaleKey: "errors.group_in_use", DiagnosticKind: "policy"},
		{Code: "group_slug_conflict", Status: http.StatusConflict, LocaleKey: "errors.group_slug_conflict", DiagnosticKind: "validation"},
		{Code: "manual_group_exists", Status: http.StatusConflict, LocaleKey: "errors.manual_group_exists", DiagnosticKind: "policy"},
		{Code: "login_images_full", Status: http.StatusConflict, LocaleKey: "errors.login_images_full", DiagnosticKind: "policy"},
		{Code: "login_image_not_found", Status: http.StatusNotFound, LocaleKey: "errors.login_image_not_found", DiagnosticKind: "resource"},
		{Code: "unsplash_key_required", Status: http.StatusBadRequest, LocaleKey: "errors.unsplash_key_required", DiagnosticKind: "validation", Recovery: "fix_input"},
		{Code: "unsplash_key_invalid", Status: http.StatusBadRequest, LocaleKey: "errors.unsplash_key_invalid", DiagnosticKind: "validation", Recovery: "fix_input"},
		{Code: "unsplash_unreachable", Status: http.StatusBadGateway, LocaleKey: "errors.unsplash_unreachable", DiagnosticKind: "system", Retryable: true, Recovery: "retry"},
		{Code: "unsplash_key_in_use", Status: http.StatusConflict, LocaleKey: "errors.unsplash_key_in_use", DiagnosticKind: "policy"},
		{Code: "pixabay_key_required", Status: http.StatusBadRequest, LocaleKey: "errors.pixabay_key_required", DiagnosticKind: "validation", Recovery: "fix_input"},
		{Code: "pixabay_key_invalid", Status: http.StatusBadRequest, LocaleKey: "errors.pixabay_key_invalid", DiagnosticKind: "validation", Recovery: "fix_input"},
		{Code: "pixabay_unreachable", Status: http.StatusBadGateway, LocaleKey: "errors.pixabay_unreachable", DiagnosticKind: "system", Retryable: true, Recovery: "retry"},
		{Code: "pixabay_key_in_use", Status: http.StatusConflict, LocaleKey: "errors.pixabay_key_in_use", DiagnosticKind: "policy"},
		{Code: "wallpaper_not_configured", Status: http.StatusNotFound, LocaleKey: "errors.wallpaper_not_configured", DiagnosticKind: "resource"},
		{Code: "wallpaper_unavailable", Status: http.StatusServiceUnavailable, LocaleKey: "errors.wallpaper_unavailable", DiagnosticKind: "system", Retryable: true, Recovery: "retry"},
		{Code: "invalid_group_rule", Status: http.StatusBadRequest, LocaleKey: "errors.invalid_group_rule", DiagnosticKind: "validation", DetailKeys: map[string]struct{}{"path": {}, "reason": {}}},
		// PHB-148 local account emails. email_unavailable deliberately says
		// nothing about who holds the address; email_taken is the admin-only
		// variant that admits a conflict exists.
		{Code: "email_invalid", Status: http.StatusUnprocessableEntity, LocaleKey: "errors.email_invalid", DiagnosticKind: "validation"},
		{Code: "email_limit_reached", Status: http.StatusConflict, LocaleKey: "errors.email_limit_reached", DiagnosticKind: "policy"},
		{Code: "email_exists", Status: http.StatusConflict, LocaleKey: "errors.email_exists", DiagnosticKind: "validation"},
		{Code: "email_unavailable", Status: http.StatusConflict, LocaleKey: "errors.email_unavailable", DiagnosticKind: "policy"},
		{Code: "email_taken", Status: http.StatusConflict, LocaleKey: "errors.email_taken", DiagnosticKind: "policy"},
		{Code: "email_not_verified_for_primary", Status: http.StatusConflict, LocaleKey: "errors.email_not_verified_for_primary", DiagnosticKind: "policy"},
		{Code: "email_primary_undeletable", Status: http.StatusConflict, LocaleKey: "errors.email_primary_undeletable", DiagnosticKind: "policy"},
		{Code: "email_code_invalid", Status: http.StatusUnprocessableEntity, LocaleKey: "errors.email_code_invalid", DiagnosticKind: "validation", DetailKeys: map[string]struct{}{"attemptsRemaining": {}}},
		{Code: "email_code_expired", Status: http.StatusGone, LocaleKey: "errors.email_code_expired", DiagnosticKind: "validation", Recovery: "retry"},
		{Code: "email_already_verified", Status: http.StatusConflict, LocaleKey: "errors.email_already_verified", DiagnosticKind: "validation"},
		{Code: "email_delivery_unavailable", Status: http.StatusConflict, LocaleKey: "errors.email_delivery_unavailable", DiagnosticKind: "system"},
		{Code: "email_delivery_failed", Status: http.StatusBadGateway, LocaleKey: "errors.email_delivery_failed", DiagnosticKind: "system", Retryable: true, Recovery: "retry"},
		{Code: "email_not_found", Status: http.StatusNotFound, LocaleKey: "errors.email_not_found", DiagnosticKind: "resource"},
	}
	if err := weberr.Register(defs); err != nil {
		panic(fmt.Sprintf("authn: failed to register error definitions: %v", err))
	}
}

// AuthError is the canonical error type returned from auth checks and handlers.
// The Code is the registered weberr code (the single source of truth for
// HTTP status, locale key, and diagnostic kind). Message is vestigial —
// kept for internal logging only and NEVER serialized to the wire. The
// typed Huma path and writeAuthErr both project AuthError into a
// weberr.PublicError via the PublicError() method.
//
// Details carries curated safe detail values (e.g. allowed roles,
// retryAfterSeconds) validated against the registry's DetailKeys.
//
// RetryAfter is optional; when non-zero, HTTP error writers emit a Retry-After
// header with the duration rounded up to whole seconds. Used by 429 responses
// (rate-limit and factor-lockout) to give clients a back-off hint.
type AuthError struct {
	Status     int
	Code       string
	Message    string
	Details    map[string]any
	RetryAfter time.Duration
}

func (e *AuthError) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// PublicError projects this AuthError into a weberr.PublicError for the wire
// envelope. Implements weberr.PublicErrorProvider so weberr.AsPublic can
// extract the public error without importing authn. The details map is
// validated against the registry at New time; here we trust it.
func (e *AuthError) PublicError() *weberr.PublicError {
	return &weberr.PublicError{
		Code:    e.Code,
		Details: e.Details,
	}
}

func newErr(status int, code, message string) *AuthError {
	return &AuthError{Status: status, Code: code, Message: message}
}

// Constructors return fresh values so callers can decorate / re-wrap without
// sharing state.

func ErrNoSession() *AuthError {
	return newErr(http.StatusUnauthorized, "no_session", "请先登录")
}

// ErrAccountNotSignedIn: the account a request names in
// X-Prohibitorum-Account is not signed in on this browser.
func ErrAccountNotSignedIn() *AuthError {
	return newErr(http.StatusUnauthorized, "account_not_signed_in", "这个账号没有在此浏览器中登录")
}

// ErrAccountLimitReached: signing in one more account would exceed the
// per-browser account cap.
func ErrAccountLimitReached() *AuthError {
	return newErr(http.StatusConflict, "account_limit_reached", "这个浏览器已登录的账号数达到上限")
}

// ErrAccountChooserExpired: the account chooser ticket is missing or expired.
func ErrAccountChooserExpired() *AuthError {
	return newErr(http.StatusNotFound, "account_chooser_expired", "账号选择已过期")
}

// ErrAppAccessDenied: the account chosen for an application has no access to
// it.
func ErrAppAccessDenied() *AuthError {
	return newErr(http.StatusForbidden, "app_access_denied", "这个账号无权使用该应用")
}

func ErrNotAdmin() *AuthError {
	return newErr(http.StatusForbidden, "not_admin", "需要管理员权限")
}

func ErrPermissionDenied() *AuthError {
	return newErr(http.StatusForbidden, "permission_denied", "权限不足")
}

func ErrAccountDisabled() *AuthError {
	return newErr(http.StatusForbidden, "account_disabled", "账户已禁用")
}

func ErrLastAdmin() *AuthError {
	return newErr(http.StatusConflict, "last_admin", "无法降级、禁用或删除唯一的管理员")
}

// ErrAdminCannotBeDisabled rejects an update that would leave an account in
// the role=admin AND disabled=true state. Admins must be demoted to a
// non-admin role before they can be disabled. Keeps the active-admin set cleanly
// defined.
func ErrAdminCannotBeDisabled() *AuthError {
	return &AuthError{Code: "admin_cannot_be_disabled", Status: 409,
		Message: "无法禁用管理员账户，请先降级为非管理员角色"}
}

// ErrCannotDeleteSelf rejects an admin's attempt to delete their own account.
// Recoverable but surprising — ask another admin instead.
func ErrCannotDeleteSelf() *AuthError {
	return &AuthError{Code: "cannot_delete_self", Status: 409,
		Message: "无法删除自己的账户，请联系其他管理员"}
}

func ErrUsernameTaken() *AuthError {
	return newErr(http.StatusConflict, "username_taken", "用户名已存在")
}

// ErrInvitationGroupsUnavailable reports only the saved group IDs that can no
// longer be applied. Group names and types are deliberately omitted.
func ErrInvitationGroupsUnavailable(groupIDs []int32) *AuthError {
	return &AuthError{
		Status:  http.StatusConflict,
		Code:    "invitation_groups_unavailable",
		Message: "One or more invitation groups are unavailable.",
		Details: map[string]any{"groupIds": append([]int32(nil), groupIDs...)},
	}
}

func ErrEnrollmentExpired() *AuthError {
	return newErr(http.StatusGone, "enrollment_expired", "邀请链接已过期")
}

func ErrEnrollmentConsumed() *AuthError {
	return newErr(http.StatusGone, "enrollment_consumed", "邀请链接已使用")
}

// ErrEnrollmentFederationRequired is returned by the WebAuthn-based
// enrollment endpoints when the invite has been bound to a specific
// upstream IdP (expected_upstream_idp_slug set). The invitee MUST redeem
// via /api/prohibitorum/enrollments/{token}/start-federation; using the
// password+passkey enrollment path would silently override the admin's
// "must federate via this IdP" policy. Closes audit finding M1-int.
func ErrEnrollmentFederationRequired() *AuthError {
	return newErr(http.StatusBadRequest, "enrollment_federation_required",
		"此邀请须通过身份联合注册，请使用联合身份注册链接")
}

// ErrEnrollmentMethodNotAllowed is returned by the password+TOTP enrollment
// endpoints when the enrollment's intent does not permit that method. Only the
// first-admin bootstrap is passkey-only; every other intent (invite,
// federated_register, reset) allows passkey OR password+TOTP. The passkey
// ceremony remains available for all intents.
func ErrEnrollmentMethodNotAllowed() *AuthError {
	return newErr(http.StatusBadRequest, "enrollment_method_not_allowed",
		"此注册流程不支持密码+TOTP，请使用 Passkey 注册")
}

// ErrBadRequest is the generic 400 for malformed request bodies / out-of-range
// inputs where a finer-grained code would leak implementation detail or
// doesn't add operational value (e.g., password length bounds — exposing
// "too long" vs "too short" lets an attacker probe the boundary). Handlers
// should prefer a specific code when the failure mode is genuinely
// user-actionable; ErrBadRequest is the catch-all.
func ErrBadRequest() *AuthError {
	return newErr(http.StatusBadRequest, "bad_request", "请求参数无效")
}

// ErrInvalidConsentTicket is returned when a consent ticket is missing, expired,
// already used, or belongs to another account.
func ErrInvalidConsentTicket() *AuthError {
	return newErr(http.StatusBadRequest, "invalid_consent_ticket", "授权请求已失效，请重新发起登录")
}

// ErrRequireIdentityTicketExpired is the require-identity page's request that
// is gone, expired, or belongs to another session.
func ErrRequireIdentityTicketExpired() *AuthError {
	return newErr(http.StatusGone, "require_identity_ticket_expired", "验证请求已失效，请回到应用重新开始")
}

// AllowedRoles is the complete account-role vocabulary accepted by admin
// account updates and enrollment invitations.
var AllowedRoles = []string{"user", "admin"}

// IsValidRole reports whether role belongs to the supported account-role
// vocabulary.
func IsValidRole(role string) bool {
	for _, allowed := range AllowedRoles {
		if role == allowed {
			return true
		}
	}
	return false
}

func ErrInvalidRole() *AuthError {
	return &AuthError{
		Status:  http.StatusBadRequest,
		Code:    "invalid_role",
		Message: "角色无效",
		Details: map[string]any{"allowed": append([]string(nil), AllowedRoles...)},
	}
}

func ErrInvalidManagerRole() *AuthError {
	return newErr(http.StatusBadRequest, "invalid_manager_role", "目标账户已禁用")
}

func ErrInvalidUsername() *AuthError {
	return newErr(http.StatusBadRequest, "invalid_username", "用户名必须为 2-32 个小写字母、数字、下划线或连字符")
}

func ErrInvalidNickname() *AuthError {
	return newErr(http.StatusBadRequest, "invalid_nickname", "昵称必须为 1-60 个字符且不含控制字符")
}

func ErrInvalidDisplayName() *AuthError {
	return newErr(http.StatusBadRequest, "invalid_display_name", "显示名长度必须为 1-128 字符且不含控制字符")
}

// ErrInvalidForwardAuthHost is a forward-auth application host that is not a
// lowercase DNS name (oidc.CanonicalForwardAuthHost).
func ErrInvalidForwardAuthHost() *AuthError {
	return newErr(http.StatusBadRequest, "invalid_forward_auth_host", "主机名必须是不含协议和端口的域名，例如 app.example.com")
}

// ErrForwardAuthHostTaken is a forward-auth host another application already
// uses.
func ErrForwardAuthHostTaken() *AuthError {
	return newErr(http.StatusConflict, "forward_auth_host_taken", "该主机名已被其他前向认证应用使用")
}

func ErrUsernameImmutable() *AuthError {
	return newErr(http.StatusBadRequest, "username_immutable", "用户名不可修改")
}

func ErrLastPasskey() *AuthError {
	return newErr(http.StatusBadRequest, "last_passkey", "无法删除最后一把密钥")
}

// ErrWouldRemoveLastFactorAuth is returned by DisableNonWebAuthnFallbacks when
// removing password+TOTP would leave the account with no passkeys and no usable
// federated identity, which would lock the account out entirely. Status 409
// Conflict; the caller must add a passkey or link a federated identity first.
func ErrWouldRemoveLastFactorAuth() *AuthError {
	return newErr(http.StatusConflict, "would_remove_last_factor", "无法撤销密码和 TOTP：账户将无任何可用登录方式，请先添加 Passkey 或联合身份")
}

// ErrLoginCredentialUnknown is returned only when the asserted credential ID
// has no webauthn_credential row — the passkey was revoked, or its account was
// deleted (the row cascades). The client relays it to the password manager
// through PublicKeyCredential.signalUnknownCredential, which removes the
// passkey, so lookup failures (database errors) must never map here. Distinct
// from account_disabled (account and credential exist but are locked out).
func ErrLoginCredentialUnknown() *AuthError {
	return newErr(http.StatusUnauthorized, "login_credential_unknown", "该 passkey 已不在本站登记")
}

// ErrLoginVerificationFailed is returned when the credential's assertion
// signature, attestation, or other cryptographic verification fails.
func ErrLoginVerificationFailed() *AuthError {
	return newErr(http.StatusUnauthorized, "login_verification_failed", "凭证验证失败，请重试")
}

// ErrCeremonyExpired is returned when the challenge has expired (typically
// the 60s registration / 5min KV stash timeout).
func ErrCeremonyExpired() *AuthError {
	return newErr(http.StatusBadRequest, "ceremony_expired", "操作已超时，请重试")
}

// ErrCeremonyMissing is returned when the ceremony KV stash is gone (user
// hit /complete without a matching /begin, or the server restarted).
func ErrCeremonyMissing() *AuthError {
	return newErr(http.StatusBadRequest, "ceremony_missing", "Passkey 流程已失效，请重新开始")
}

// ErrCeremonyState is returned for unexpected ceremony-state problems
// (KV JSON unmarshal failure, missing bootstrap/invite ceremony struct).
// This is a 500-class — clients can't fix it by retrying.
func ErrCeremonyState() *AuthError {
	return newErr(http.StatusInternalServerError, "ceremony_state_invalid", "Passkey 流程状态异常，请重试")
}

// ErrRegistrationCredentialExists is returned when the user tries to register
// the same authenticator twice — go-webauthn's excludeCredentials check.
func ErrRegistrationCredentialExists() *AuthError {
	return newErr(http.StatusConflict, "credential_already_registered", "此设备的 Passkey 已注册")
}

// ErrRegistrationFailed is the generic friendly-fallback for registration
// ceremony errors not classified above. Server logs the raw detail at WARN.
func ErrRegistrationFailed() *AuthError {
	return newErr(http.StatusBadRequest, "registration_failed", "注册失败，请重试")
}

// ErrLoginFailed is the generic friendly-fallback for login ceremony errors
// not classified above. Server logs the raw detail at WARN.
func ErrLoginFailed() *AuthError {
	return newErr(http.StatusUnauthorized, "login_failed", "登录失败，请重试")
}

// ErrBadCredentials is the username-enumeration-safe response for step-1 of
// the Password+TOTP login: same code/message whether the username doesn't
// exist, the account has no password, or the password is wrong.
func ErrBadCredentials() *AuthError {
	return newErr(http.StatusUnauthorized, "bad_credentials", "用户名或密码错误")
}

// ErrPartialSessionInvalid is returned when a step-2 verify (TOTP or recovery
// code) presents a partial-session token that's missing, expired, or already
// consumed. Collapses all three into one code — no useful signal for an
// attacker probing token validity.
func ErrPartialSessionInvalid() *AuthError {
	return newErr(http.StatusUnauthorized, "partial_session_invalid", "登录会话已过期，请重新登录")
}

func ErrAccountNotFound() *AuthError {
	return newErr(http.StatusNotFound, "account_not_found", "账户不存在")
}

func ErrCredentialNotFound() *AuthError {
	return newErr(http.StatusNotFound, "credential_not_found", "凭证不存在")
}

func ErrDiagnosticNotFound() *AuthError {
	return newErr(http.StatusNotFound, "diagnostic_not_found", "Diagnostic record not found.")
}

// ErrInvitationNotFound differentiates "token doesn't exist as a pending
// invitation" from "token consumed/expired" so the admin UI can show a clean
// message. We do NOT distinguish never-existed vs already-consumed/expired
// (mirrors the LoadEnrollment design — don't leak token-existence to clients).
func ErrInvitationNotFound() *AuthError {
	return &AuthError{Code: "invitation_not_found", Status: 404,
		Message: "邀请不存在"}
}

func ErrNotBootstrapped() *AuthError {
	return newErr(http.StatusServiceUnavailable, "not_bootstrapped", "系统尚未初始化，请在服务器上运行 `prohibitorum enroll-admin`")
}

// ErrMaintenanceMode is returned to non-admin principals while maintenance mode
// is on: login, dashboard self-service, OIDC/SAML SSO, and the forward-auth
// gateway all reject with it. Admins are exempt so they can still manage the
// instance and lift the mode. Status 503 (temporary, not a permanent denial)
// with a code the dashboard maps to the maintenance screen.
func ErrMaintenanceMode() *AuthError {
	return newErr(http.StatusServiceUnavailable, "maintenance_mode", "系统正在维护中，请稍后再试")
}

// ErrMaintenanceDefaultNoticeRequired is returned by the maintenance settings
// PUT when some language has a notice but the default language does not: the
// default language is every visitor's fallback, so it must be filled in.
func ErrMaintenanceDefaultNoticeRequired() *AuthError {
	return newErr(http.StatusBadRequest, "maintenance_default_notice_required", "默认语言也需要填写维护通知")
}

// Pairing errors — same not-found / state policy as enrollment: collapse
// "never existed", "expired", and "consumed" into one code so an attacker
// can't probe code validity.

func ErrPairingNotFound() *AuthError {
	return newErr(http.StatusNotFound, "pairing_not_found", "配对码无效、已使用或已过期")
}

func ErrPairingState() *AuthError {
	return newErr(http.StatusConflict, "pairing_state", "配对状态不允许此操作")
}

func ErrPairingExpired() *AuthError {
	return newErr(http.StatusGone, "pairing_expired", "配对码已过期，请重新生成")
}

func ErrPairingNotApproved() *AuthError {
	return newErr(http.StatusPreconditionRequired, "pairing_not_approved", "配对尚未在已登录设备上批准")
}

// ErrRateLimited is returned when a per-account or per-session bucket is full
// (no bucket is keyed on the client IP). password.ErrBusy, the answer when
// every argon2id slot stays taken, carries the same code and message.
// Status 429 lets clients (and proxies) treat it as a back-off signal; the
// handler should also populate Retry-After when possible.
func ErrRateLimited() *AuthError {
	return newErr(http.StatusTooManyRequests, "rate_limited", "请求过于频繁，请稍后再试")
}

// ErrFactorLocked is returned when an auth_throttle lockout window is active
// for a (account, factor) pair. RetryAfter carries the remaining lockout
// duration so the HTTP handler can set a Retry-After header.
func ErrFactorLocked(retryAfter time.Duration) *AuthError {
	secs := int((retryAfter + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return &AuthError{
		Status:     http.StatusTooManyRequests,
		Code:       "factor_locked",
		Message:    "尝试次数过多，请稍后再试",
		Details:    map[string]any{"retryAfterSeconds": secs},
		RetryAfter: retryAfter,
	}
}

// ErrSudoRequired is returned when a sensitive action needs a fresh
// WebAuthn assertion within the sudo window. Status 401 with a code the
// dashboard can branch on to trigger the sudo flow + retry.
func ErrSudoRequired() *AuthError {
	return newErr(http.StatusUnauthorized, "sudo_required", "敏感操作需要重新验证 Passkey")
}

// ErrPATInvalid is returned when an X-Prohibitorum-PAT header is malformed or
// names no usable token (unknown, expired, revoked, or ownerless).
func ErrPATInvalid() *AuthError {
	return newErr(http.StatusUnauthorized, "pat_invalid", "访问令牌无效")
}

// ErrPATAPINotAllowed is returned when a token limited to forward-auth
// applications calls the management API.
func ErrPATAPINotAllowed() *AuthError {
	return newErr(http.StatusForbidden, "pat_api_not_allowed", "该访问令牌不能用于账户 API")
}

// ErrCrossOriginRequest is returned by the global cross-origin protection
// middleware when a non-safe-method request arrives from another site — the
// session-cookie-writing management API is same-origin only.
func ErrCrossOriginRequest() *AuthError {
	return newErr(http.StatusForbidden, "cross_origin_request", "该请求来自其他网站，已被拒绝。请从本站页面重新操作。")
}

// ErrPATBrowserSessionRequired is returned when a PAT calls a route that needs
// a browser session.
func ErrPATBrowserSessionRequired() *AuthError {
	return newErr(http.StatusForbidden, "pat_browser_session_required", "该操作需要在浏览器中登录后进行")
}

// ErrSudoMethodUnavailable is returned by /me/sudo/begin when the caller
// requests an elevation method (webauthn, password_totp, recovery_code) the
// account isn't enrolled in. The dashboard should consult
// /me/sudo/methods first; this error is a safety net.
func ErrSudoMethodUnavailable() *AuthError {
	return newErr(http.StatusBadRequest, "sudo_method_unavailable", "当前账户未启用所请求的二次验证方式")
}

func ErrSessionNotFound() *AuthError {
	return newErr(http.StatusNotFound, "session_not_found", "会话不存在或已过期")
}

func ErrCannotRevokeCurrentSession() *AuthError {
	return newErr(http.StatusConflict, "cannot_revoke_current_session", "无法从此处撤销当前会话，请使用「退出登录」")
}

// ErrEmailNotVerified is returned by federation/oidc auto_provision when the
// upstream IdP did not assert email_verified=true on the ID token and the
// per-IdP require_verified_email flag is set. Defense against an upstream
// that lets a user register with someone else's address.
func ErrEmailNotVerified() *AuthError {
	return newErr(http.StatusForbidden, "email_not_verified", "上游 IdP 未确认电子邮件，禁止自动开户")
}

// ErrUsernameCollision is returned by federation/oidc auto_provision when the
// upstream's preferred_username matches an existing local account. Admin
// intervention required — automatic merging is unsafe because the existing
// account may belong to a different person.
func ErrUsernameCollision() *AuthError {
	return newErr(http.StatusForbidden, "username_collision", "用户名已存在于本地，需管理员介入")
}

// ErrInviteRequired is returned by federation/oidc when an upstream identity
// has no prior account_identity row and the IdP mode is invite_only (or
// equivalent — e.g., domain not in allowed_domains under auto_provision).
// Collapses the two cases under one code so callers don't probe for which.
func ErrInviteRequired() *AuthError {
	return newErr(http.StatusForbidden, "invite_required", "此身份源仅限受邀注册，请联系管理员获取邀请")
}

// ErrLinkRequired is returned by federation/oidc when an upstream identity
// has no prior account_identity row and the IdP mode is link_only. The user
// must first sign in via another method and then link this upstream from
// the "我的身份" page.
func ErrLinkRequired() *AuthError {
	return newErr(http.StatusForbidden, "link_required", "此身份源仅限已绑定账户使用，请先以其他方式登录后在「我的身份」中绑定")
}

// ErrFederationSignInDisabled is returned when a sign-in flow starts on or
// verifies against a provider whose allow_sign_in is off. The identity can
// still be used to accept an invitation or to link from a signed-in account.
func ErrFederationSignInDisabled() *AuthError {
	return newErr(http.StatusForbidden, "federation_sign_in_disabled", "此身份源不能用于登录，请用其他方式登录后在账号中绑定它")
}

// ErrUpstreamIDPLinkOnly is returned when an invitation is bound to a
// link_only provider, which can never create an account.
func ErrUpstreamIDPLinkOnly() *AuthError {
	return newErr(http.StatusBadRequest, "upstream_idp_link_only", "此身份源仅限账号绑定，不能用来接受邀请")
}

// ErrFederationStateInvalid is returned by federation/oidc callback handlers
// when the per-flow KV state is missing, expired, single-use already
// consumed, iss-mismatched, session-swapped, or code-exchange-failed. The
// failure modes are deliberately collapsed under one code: an attacker who
// can probe state validity from outside the flow gains a side channel into
// the federation pipeline. The audit log carries the structured reason for
// operators; the wire response does not.
func ErrFederationStateInvalid() *AuthError {
	return newErr(http.StatusUnauthorized, "federation_state_invalid", "联合登录流程已失效，请重新发起")
}

// ErrLastSignInMethod is returned by /me/identities/{id}/unlink (Task 8) when
// removing the identity would leave the account with zero sign-in methods.
// Callers must add another method (passkey, password+TOTP, or another
// federated identity) before unlinking the last one.
func ErrLastSignInMethod() *AuthError {
	return newErr(http.StatusBadRequest, "last_sign_in_method", "无法移除最后一种登录方式，请先添加其他方式")
}

// ErrInvalidReturnTo is returned by federation HTTP handlers (Task 7) when the
// return_to query param fails origin-allowlist validation. Defense against
// open-redirect via a federation round-trip.
func ErrInvalidReturnTo() *AuthError {
	return newErr(http.StatusBadRequest, "invalid_return_to", "return_to 不在允许的来源内")
}

// ErrUpstreamError is returned by /federation/oidc/{slug}/callback (Task 7)
// when the upstream OP responds with an error= query param. The upstream
// error code is carried in details (upstreamCode) so the frontend can
// display it. The raw description is NOT included in details — it is
// unchecked upstream text that may carry unsafe content. The description
// is logged to the audit log by the handler.
func ErrUpstreamError(upstreamCode, description string) *AuthError {
	details := map[string]any{}
	if upstreamCode != "" {
		details["upstreamCode"] = upstreamCode
	}
	return &AuthError{
		Status:  http.StatusBadRequest,
		Code:    "upstream_error",
		Message: "上游 IdP 拒绝授权",
		Details: details,
	}
}

// ErrActiveKeyNoReplacement is returned when an admin tries to retire the
// active signing key before activating a replacement. Status 409 Conflict.
func ErrActiveKeyNoReplacement() *AuthError {
	return newErr(http.StatusConflict, "active_key_no_replacement", "Activate a replacement key before retiring the active signing key.")
}

// ErrClientNotFound is returned when an OIDC client lookup by client_id yields
// no row. Status 404.
func ErrClientNotFound() *AuthError {
	return newErr(http.StatusNotFound, "client_not_found", "OIDC client not found.")
}

// ErrUpstreamIDPNotFound is returned when an upstream IdP lookup by slug yields
// no row. Status 404.
func ErrUpstreamIDPNotFound() *AuthError {
	return newErr(http.StatusNotFound, "upstream_idp_not_found", "Upstream IdP not found.")
}

func ErrProviderNotReady() *AuthError {
	return newErr(http.StatusServiceUnavailable, "provider_not_ready", "The identity provider is not ready.")
}

func ErrVRChatOperatorCredentialsInvalid() *AuthError {
	return newErr(http.StatusUnprocessableEntity, "vrchat_operator_credentials_invalid", "VRChat operator credentials are invalid.")
}

func ErrVRChatOperatorChallengeInvalid() *AuthError {
	return newErr(http.StatusGone, "vrchat_operator_challenge_invalid", "VRChat operator challenge is invalid.")
}

func ErrVRChatOperatorCodeInvalid() *AuthError {
	return newErr(http.StatusUnprocessableEntity, "vrchat_operator_code_invalid", "VRChat operator verification code is invalid.")
}

func ErrUpstreamRateLimited(retryAfter time.Duration) *AuthError {
	err := newErr(http.StatusTooManyRequests, "upstream_rate_limited", "The upstream provider rate limited the request.")
	err.RetryAfter = retryAfter
	return err
}

func ErrUpstreamTemporarilyUnavailable() *AuthError {
	return newErr(http.StatusServiceUnavailable, "upstream_temporarily_unavailable", "The upstream provider is temporarily unavailable.")
}

func ErrVRChatIdentityInvalid() *AuthError {
	return newErr(http.StatusBadRequest, "vrchat_identity_invalid", "The VRChat identity is invalid.")
}

func ErrVRChatProofMissing() *AuthError {
	return newErr(http.StatusConflict, "vrchat_proof_missing", "The VRChat profile proof is missing.")
}

func ErrLocalUsernameRequired() *AuthError {
	return newErr(http.StatusConflict, "local_username_required", "A local username is required.")
}

func ErrFederationActionInvalid() *AuthError {
	return newErr(http.StatusConflict, "federation_action_invalid", "The federation action is no longer current.")
}

func ErrFederationIdentityConflict(slug, federationName string) *AuthError {
	return withFederationDetails(newErr(http.StatusConflict, "federation_identity_conflict", "The upstream identity is already linked."), slug, federationName)
}

func ErrFederationInviteProviderMismatch(slug, federationName string) *AuthError {
	return withFederationDetails(newErr(http.StatusConflict, "federation_invite_provider_mismatch", "The invitation cannot be used with this identity provider."), slug, federationName)
}

// withFederationDetails names the provider on a fresh error: details.federation
// is its slug, which a browser redirect carries so the error page can look the
// name up, and details.federationName its display name for JSON responses.
func withFederationDetails(err *AuthError, slug, name string) *AuthError {
	slug, name = strings.TrimSpace(slug), strings.TrimSpace(name)
	if slug == "" && name == "" {
		return err
	}
	err.Details = map[string]any{}
	if slug != "" {
		err.Details["federation"] = slug
	}
	if name != "" {
		err.Details["federationName"] = name
	}
	return err
}

// WithFederation returns a copy of err naming the provider that failed:
// details.federation is its slug and details.federationName its display name.
// A browser redirect to the error page carries only the slug, so the page
// shows the name the server holds for it rather than text from the link.
// It applies only to a direct *AuthError whose registered code allows the
// provider details, when name is non-empty and err names no provider yet.
// Every other error, including a wrapped one, is returned unchanged. Callers
// pass a provider that is known and enabled.
func WithFederation(err error, slug, name string) error {
	ae, ok := err.(*AuthError)
	slug, name = strings.TrimSpace(slug), strings.TrimSpace(name)
	if !ok || ae == nil || name == "" {
		return err
	}
	if definition, ok := weberr.DefinitionFor(ae.Code); !ok {
		return err
	} else if _, allowed := definition.DetailKeys["federationName"]; !allowed {
		return err
	}
	if existing, _ := ae.Details["federationName"].(string); existing != "" {
		return err
	}
	named := *ae
	named.Details = make(map[string]any, len(ae.Details)+2)
	for key, value := range ae.Details {
		named.Details[key] = value
	}
	if slug != "" {
		named.Details["federation"] = slug
	}
	named.Details["federationName"] = name
	return &named
}

// ErrClientAlreadyExists is returned when an OIDC client insert violates the
// unique constraint on client_id. Status 409.
func ErrClientAlreadyExists() *AuthError {
	return newErr(http.StatusConflict, "oidc_client_already_exists", "An OIDC client with this client_id already exists.")
}

// ErrInvalidRedirectURI is returned when a redirect or post-logout redirect
// URI cannot be registered (oidc.ValidateRedirectURIs). Status 400.
func ErrInvalidRedirectURI() *AuthError {
	return newErr(http.StatusBadRequest, "invalid_redirect_uri", "A redirect URI is not an absolute URI without a fragment, user information or wildcard.")
}

// ErrUpstreamIDPAlreadyExists is returned when an upstream IdP insert violates
// the unique constraint on slug. Status 409.
func ErrUpstreamIDPAlreadyExists() *AuthError {
	return newErr(http.StatusConflict, "upstream_idp_already_exists", "An upstream IdP with this slug already exists.")
}

// ErrSAMLApplicationAlreadyExists is returned when a SAML SP insert violates the
// unique constraint on entity_id. Status 409.
func ErrSAMLApplicationAlreadyExists() *AuthError {
	return newErr(http.StatusConflict, "saml_application_already_exists", "A SAML application with this entity_id already exists.")
}

// ErrGroupNotFound is returned when a group lookup by ID yields no row.
// Status 404.
func ErrGroupNotFound() *AuthError {
	return newErr(http.StatusNotFound, "group_not_found", "Group not found.")
}

// ErrGroupInUse prevents deleting a global group while applications select it.
func ErrGroupInUse() *AuthError {
	return newErr(http.StatusConflict, "group_in_use", "Remove this group from every application before deleting it.")
}

// ErrGroupSlugConflict is returned when a group insert or update violates the
// unique constraint on slug. Status 409.
func ErrGroupSlugConflict() *AuthError {
	return newErr(http.StatusConflict, "group_slug_conflict", "A group with this slug already exists.")
}

// ErrManualGroupExists is returned when an application already has its one
// permitted manual policy group. Status 409.
func ErrManualGroupExists() *AuthError {
	return newErr(http.StatusConflict, "manual_group_exists", "This application already has a manual group.")
}

// ErrLoginImagesFull is returned when the sign-in page already has
// branding.MaxLoginImages background images. Status 409.
func ErrLoginImagesFull() *AuthError {
	return newErr(http.StatusConflict, "login_images_full", "The sign-in page already has 10 background images.")
}

// ErrLoginImageNotFound is returned for an unknown sign-in background image. Status 404.
func ErrLoginImageNotFound() *AuthError {
	return newErr(http.StatusNotFound, "login_image_not_found", "Sign-in background image not found.")
}

// ErrUnsplashKeyRequired is returned when the Unsplash source is selected with
// no access key given or saved. Status 400.
func ErrUnsplashKeyRequired() *AuthError {
	return newErr(http.StatusBadRequest, "unsplash_key_required", "The Unsplash background needs an access key.")
}

// ErrUnsplashKeyInvalid is returned when Unsplash rejects an access key. Status 400.
func ErrUnsplashKeyInvalid() *AuthError {
	return newErr(http.StatusBadRequest, "unsplash_key_invalid", "Unsplash did not accept this access key.")
}

// ErrUnsplashUnreachable is returned when a key cannot be checked because
// Unsplash did not answer. Status 502.
func ErrUnsplashUnreachable() *AuthError {
	return newErr(http.StatusBadGateway, "unsplash_unreachable", "Unsplash could not be reached to check the access key.")
}

// ErrUnsplashKeyInUse prevents removing the key while the saved background is
// Unsplash. Status 409.
func ErrUnsplashKeyInUse() *AuthError {
	return newErr(http.StatusConflict, "unsplash_key_in_use", "Switch the background away from Unsplash before removing its key.")
}

// ErrPixabayKeyRequired is returned when the Pixabay source is selected with
// no API key given or saved. Status 400.
func ErrPixabayKeyRequired() *AuthError {
	return newErr(http.StatusBadRequest, "pixabay_key_required", "The Pixabay background needs an API key.")
}

// ErrPixabayKeyInvalid is returned when Pixabay rejects an API key. Status 400.
func ErrPixabayKeyInvalid() *AuthError {
	return newErr(http.StatusBadRequest, "pixabay_key_invalid", "Pixabay did not accept this API key.")
}

// ErrPixabayUnreachable is returned when a key cannot be checked because
// Pixabay did not answer. Status 502.
func ErrPixabayUnreachable() *AuthError {
	return newErr(http.StatusBadGateway, "pixabay_unreachable", "Pixabay could not be reached to check the API key.")
}

// ErrPixabayKeyInUse prevents removing the key while the saved background is
// Pixabay. Status 409.
func ErrPixabayKeyInUse() *AuthError {
	return newErr(http.StatusConflict, "pixabay_key_in_use", "Switch the background away from Pixabay before removing its key.")
}

// ErrWallpaperNotConfigured is returned by the wallpaper endpoint when the
// background source is no picture service. Status 404.
func ErrWallpaperNotConfigured() *AuthError {
	return newErr(http.StatusNotFound, "wallpaper_not_configured", "The sign-in page does not use a picture service.")
}

// ErrWallpaperUnavailable is returned when the wallpaper upstream failed and
// nothing is cached. Status 503.
func ErrWallpaperUnavailable() *AuthError {
	return newErr(http.StatusServiceUnavailable, "wallpaper_unavailable", "The wallpaper is not available right now.")
}

// ErrInvalidGroupRule returns a curated parser/validator failure. Only the
// stable JSON path and reason are exposed; parser implementation detail stays
// server-side.
func ErrInvalidGroupRule(path, reason string) *AuthError {
	return &AuthError{
		Status:  http.StatusBadRequest,
		Code:    "invalid_group_rule",
		Message: "Invalid application group rule.",
		Details: map[string]any{"path": path, "reason": reason},
	}
}

// ----- PHB-148 email errors -------------------------------------------------

func ErrEmailInvalid() *AuthError {
	return newErr(http.StatusUnprocessableEntity, "email_invalid", "邮箱地址格式不正确")
}

func ErrEmailLimitReached() *AuthError {
	return newErr(http.StatusConflict, "email_limit_reached", "邮箱地址数量已达上限")
}

func ErrEmailExists() *AuthError {
	return newErr(http.StatusConflict, "email_exists", "这个邮箱地址已经在列表里")
}

func ErrEmailUnavailable() *AuthError {
	return newErr(http.StatusConflict, "email_unavailable", "这个地址无法使用")
}

func ErrEmailTaken() *AuthError {
	return newErr(http.StatusConflict, "email_taken", "这个地址已被另一个账户验证")
}

func ErrEmailNotVerifiedForPrimary() *AuthError {
	return newErr(http.StatusConflict, "email_not_verified_for_primary", "只有已验证的地址可以设为主邮箱")
}

func ErrEmailPrimaryUndeletable() *AuthError {
	return newErr(http.StatusConflict, "email_primary_undeletable", "主邮箱不能删除，请先把别的地址设为主邮箱")
}

func ErrEmailCodeInvalid(attemptsRemaining int) *AuthError {
	return &AuthError{
		Status:  http.StatusUnprocessableEntity,
		Code:    "email_code_invalid",
		Message: "验证码不对",
		Details: map[string]any{"attemptsRemaining": attemptsRemaining},
	}
}

func ErrEmailCodeExpired() *AuthError {
	return newErr(http.StatusGone, "email_code_expired", "验证码已失效，请重新发送")
}

func ErrEmailAlreadyVerified() *AuthError {
	return newErr(http.StatusConflict, "email_already_verified", "这个地址已经验证过了")
}

func ErrEmailDeliveryUnavailable() *AuthError {
	return newErr(http.StatusConflict, "email_delivery_unavailable", "本站没有开启邮件发送")
}

func ErrEmailDeliveryFailed() *AuthError {
	return newErr(http.StatusBadGateway, "email_delivery_failed", "邮件没有发出去，请稍后重试")
}

func ErrEmailNotFound() *AuthError {
	return newErr(http.StatusNotFound, "email_not_found", "没有这个邮箱地址")
}

// AsAuthError unwraps an error chain and returns the embedded *AuthError if any,
// or nil otherwise. Useful for handler error mapping.
func AsAuthError(err error) *AuthError {
	var a *AuthError
	if errors.As(err, &a) {
		return a
	}
	return nil
}
