package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"prohibitorum/pkg/db"
	"prohibitorum/pkg/textclean"
)

// maxDetailString bounds each string in a record's Detail. Detail values are
// codes, identifiers and short names; a longer value is cut rather than
// stored whole.
const maxDetailString = 1024

type Factor string

const (
	FactorWebAuthn       Factor = "webauthn"
	FactorPassword       Factor = "password"
	FactorTOTP           Factor = "totp"
	FactorRecoveryCode   Factor = "recovery_code"
	FactorFederationOIDC Factor = "federation_oidc"
	FactorEnrollment     Factor = "enrollment"
	FactorSession        Factor = "session"
	FactorOIDCClient     Factor = "oidc_client"
	FactorSAMLSP         Factor = "saml_sp"
	FactorUpstreamIDP    Factor = "upstream_idp"
	FactorSigningKey     Factor = "signing_key"
	// FactorAccount / FactorInvitation cover admin account-lifecycle and
	// invitation mutations so role escalations, disables, deletes, and invite
	// issue/revoke are visible in the audit viewer (not just the structured log).
	FactorAccount    Factor = "account"
	FactorInvitation Factor = "invitation"
	// FactorAppPolicy covers app-bound group, decision, and restriction changes.
	FactorAppPolicy Factor = "app_policy"
	// FactorPAT covers personal-access-token create/revoke.
	FactorPAT Factor = "personal_access_token"
	// FactorSettings covers instance-settings / branding / client-IP mutations
	// (previously mis-filed under FactorSigningKey).
	FactorSettings Factor = "settings"
	// FactorDiagnostic covers admin request-diagnostic lookups.
	FactorDiagnostic Factor = "diagnostic"
	// FactorAppManager covers account assignments to applications. Its value is
	// retained for audit compatibility.
	FactorAppManager Factor = "app_manager"
	// FactorEmail covers local account-email mutations: add, verify, primary
	// change, removal, verification mails, and upstream absorption.
	FactorEmail Factor = "email"
)

const (
	EventRegister     = "register"
	EventUse          = "use"
	EventFail         = "fail"
	EventRevoke       = "revoke"
	EventCloneWarning = "clone_warning"
	EventLink         = "link"
	EventUnlink       = "unlink"
	// EventIdentityVerified is emitted when a provider identity snapshot is
	// attached to an invitation (verify-then-create), before any account exists.
	EventIdentityVerified   = "identity_verified"
	EventEnrollmentIssued   = "enrollment_issued"
	EventEnrollmentConsumed = "enrollment_consumed"
	EventSessionStart       = "session_start"
	EventSessionEnd         = "session_end"
	EventFactorDisabled     = "factor_disabled"
	// EventFactorLocked is emitted by the auth throttle on the transition
	// from "unlocked or expired lockout" → "now locked" so SOC pipelines
	// can detect lockouts without counting/aggregating fail rows.
	// OWASP MFA Cheat Sheet: log and alert on anomalies. The throttle
	// owns the transition signal, so it owns the audit emission.
	EventFactorLocked = "factor_locked"
	EventUpdate       = "update"
	EventRotate       = "rotate"

	EventAccessGranted       = "access_granted"
	EventAccessRevoked       = "access_revoked"
	EventAccessRestrictedSet = "access_restricted_set"
	EventAccessDenied        = "access_denied"

	EventAppManagerAssigned = "app_manager_assigned"
	EventAppManagerRemoved  = "app_manager_removed"

	EventSudoGranted = "sudo_granted"
	EventSudoFailed  = "sudo_failed"

	// EventDiagnosticLookup is emitted by the admin diagnostic-lookup
	// endpoint every time an admin retrieves a request-diagnostic record.
	// The detail carries only the requestId (no raw cause/secrets).
	EventDiagnosticLookup = "diagnostic_lookup"

	// Email-factor events: verification_sent (a code mail went out),
	// verified (code success or admin assertion), primary_changed (the
	// downstream-visible address moved).
	EventVerificationSent = "verification_sent"
	EventVerified         = "verified"
	EventPrimaryChanged   = "primary_changed"
)

type Record struct {
	AccountID     *int32
	Factor        Factor
	Event         string
	CredentialRef *int64
	IP            *netip.Addr
	UserAgent     string
	Detail        map[string]any
}

type Writer interface {
	Record(ctx context.Context, r Record) error
}

func NewWriter(q db.Querier) Writer {
	return &dbWriter{q: q}
}

type dbWriter struct{ q db.Querier }

func (w *dbWriter) Record(ctx context.Context, r Record) error {
	// Enrich from request ctx when the call site didn't set these explicitly.
	// The RequestMeta middleware stashes them for every HTTP request; detached
	// goroutines (context.Background) carry none, which is correct.
	if r.IP == nil {
		if ip := ipFromCtx(ctx); ip != "" {
			r.IP = ParseIPOrNil(ip)
		}
	}
	if r.UserAgent == "" {
		r.UserAgent = uaFromCtx(ctx)
	}
	// Request text arrives as the client sent it. PostgreSQL refuses invalid
	// UTF-8 in text and a NUL escape in jsonb, and either would drop the whole
	// row, so both are cleaned and bounded here.
	r.UserAgent = textclean.UserAgent(r.UserAgent)
	r.Detail = cleanDetail(r.Detail)

	if id, ok := patFromCtx(ctx); ok {
		if _, set := r.Detail["pat_id"]; !set {
			d := make(map[string]any, len(r.Detail)+1)
			for k, v := range r.Detail {
				d[k] = v
			}
			d["pat_id"] = id
			r.Detail = d
		}
	}

	var detail []byte
	if r.Detail != nil {
		b, err := json.Marshal(r.Detail)
		if err != nil {
			return fmt.Errorf("audit: marshal detail: %w", err)
		}
		detail = b
	}

	var credRef pgtype.Int8
	if r.CredentialRef != nil {
		credRef = pgtype.Int8{Int64: *r.CredentialRef, Valid: true}
	}

	var ua pgtype.Text
	if r.UserAgent != "" {
		ua = pgtype.Text{String: r.UserAgent, Valid: true}
	}

	if err := w.q.InsertCredentialEvent(ctx, db.InsertCredentialEventParams{
		AccountID:     r.AccountID,
		Factor:        string(r.Factor),
		Event:         r.Event,
		CredentialRef: credRef,
		Ip:            r.IP,
		UserAgent:     ua,
		Detail:        detail,
	}); err != nil {
		return fmt.Errorf("audit: insert credential_event: %w", err)
	}
	return nil
}

// cleanDetail returns a copy of detail whose strings, at any depth, are valid
// UTF-8 without NUL and at most maxDetailString bytes. Other values pass
// through.
func cleanDetail(detail map[string]any) map[string]any {
	if detail == nil {
		return nil
	}
	out := make(map[string]any, len(detail))
	for k, v := range detail {
		out[cleanDetailString(k)] = cleanDetailValue(v)
	}
	return out
}

func cleanDetailValue(v any) any {
	switch v := v.(type) {
	case string:
		return cleanDetailString(v)
	case []string:
		out := make([]string, len(v))
		for i, s := range v {
			out[i] = cleanDetailString(s)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = cleanDetailValue(e)
		}
		return out
	case map[string]any:
		return cleanDetail(v)
	case map[string]string:
		out := make(map[string]string, len(v))
		for k, s := range v {
			out[cleanDetailString(k)] = cleanDetailString(s)
		}
		return out
	default:
		return v
	}
}

func cleanDetailString(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "\x00", "")
	return textclean.Truncate(s, maxDetailString)
}

// ParseIPOrNil returns the parsed address or nil on any parse failure.
// Convention note: not "MustX" — never panics.
func ParseIPOrNil(s string) *netip.Addr {
	if s == "" {
		return nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		host, _, splitErr := net.SplitHostPort(s)
		if splitErr != nil {
			return nil
		}
		a, err = netip.ParseAddr(host)
		if err != nil {
			return nil
		}
	}
	return &a
}
