// Package server — handle_auth_password.go
//
// Two-step Password+TOTP login. Step 1 (/auth/password/begin) verifies the
// password and issues an opaque partial-session token in KV (single-use,
// 5-min TTL, no IP/UA binding per spec D1). Step 2 (/auth/totp/verify or
// /auth/recovery-code/verify) atomically consumes the token (kv.Pop:
// single concurrent winner, single-use enforced by the store) and issues a
// real session on success.
//
// Username-enumeration / lockout-oracle defense (Bundle 1 / Fix 6 +
// spec D3): /auth/password/begin returns the same 401 bad_credentials
// AND burns the same argon2id cost for ALL four failure modes:
//   1. username unknown               — burn dummy, 401
//   2. account exists but disabled    — burn dummy, 401
//   3. account locked by throttle     — burn dummy, 401
//   4. password incorrect             — argon2id ran in Verify, 401
// The pre-bundle handler emitted 429 + Retry-After on the locked case,
// which let an attacker probe "is THIS account currently in a throttle
// lockout?" (an enumeration oracle for accounts that exist + are
// actively under attack). The throttle is still enforced server-side;
// only the response is collapsed. Step-2 (/auth/totp/verify and
// /auth/recovery-code/verify) keeps the 429 behaviour because the
// partial-session token already proved account existence in step 1.
//
// When every argon2id slot stays busy (password.ErrBusy), whichever of the
// four hashes was due did not run, and all four modes answer the same 429
// rate_limited with Retry-After: 1 (writePasswordBeginFailure), so a busy
// server is no enumeration oracle either. There is no per-IP cap here: the
// argon2id slot limit bounds the cost of a flood (PHB-181).

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/credential/password"
	"prohibitorum/pkg/credential/totp"
	"prohibitorum/pkg/kv"
	sessstore "prohibitorum/pkg/session"
)

type partialSession struct {
	AccountID       int32     `json:"account_id"`
	FactorCompleted string    `json:"factor_completed"`
	IssuedAt        time.Time `json:"issued_at"`
	// Remember carries the login page's "keep me signed in" choice from
	// step 1 to the session issued at step 2.
	Remember bool `json:"remember,omitempty"`
}

// partialSessionKey stores a partial session under the digest of its token
// (kv.TokenKey), never the token itself.
func partialSessionKey(token string) string { return kv.TokenKey("partial_session:", token) }

// writePasswordBeginFailure answers a failed /auth/password/begin. hashErr is
// the error of the argon2id run the failure branch made (the dummy, or Verify's
// own). Every branch goes through here so they cannot drift apart: a hash that
// never ran for lack of a slot is 429 rate_limited, anything else is 401
// bad_credentials.
func writePasswordBeginFailure(w http.ResponseWriter, hashErr error) {
	if errors.Is(hashErr, password.ErrBusy) {
		writeAuthErr(w, password.ErrBusy)
		return
	}
	writeAuthErr(w, authn.ErrBadCredentials())
}

// POST /api/prohibitorum/auth/password/begin
func (s *Server) handlePasswordBeginHTTP(w http.ResponseWriter, r *http.Request) {
	// Cap the body before decoding it: the fields fit easily, and an oversized
	// body is 413 for every caller, so the cap leaks nothing about accounts.
	r.Body = http.MaxBytesReader(w, r.Body, maxPasswordBeginBodyBytes)

	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		// Remember is the login page's "keep me signed in" choice;
		// absent (older clients) decodes as false.
		Remember bool `json:"remember"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Username == "" || body.Password == "" {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAuthErr(w, err)
			return
		}
		writeAuthErr(w, authn.ErrBadCredentials())
		return
	}
	// Bound the password before it reaches argon2id, matching /me/password/set.
	// Applied uniformly (before the username lookup) so it leaks no existence
	// signal (audit AUTHZ-1).
	if len(body.Password) > maxPasswordBytes {
		writeAuthErr(w, authn.ErrBadCredentials())
		return
	}

	acct, err := s.queries.GetAccountByUsername(r.Context(), body.Username)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writePasswordBeginFailure(w, s.passwordStore.VerifyAgainstDummy(r.Context(), body.Password))
			return
		}
		writeAuthErr(w, err)
		return
	}

	// Reject disabled accounts before argon2id verify, but burn equivalent
	// CPU against a dummy hash so the wall-clock cost matches the active-
	// account path (timing side-channel: leaking which usernames map to
	// disabled-but-existing accounts would defeat spec D3 enumeration
	// defense). We return ErrBadCredentials rather than ErrAccountDisabled
	// because at /begin we haven't proved possession of anything — the
	// WebAuthn path in handle_auth.go discloses disabled-state only AFTER
	// the assertion verifies. Exercised by cmd/smoke (Task 8).
	if acct.Disabled {
		writePasswordBeginFailure(w, s.passwordStore.VerifyAgainstDummy(r.Context(), body.Password))
		return
	}

	if err := s.passwordStore.Verify(r.Context(), acct.ID, body.Password); err != nil {
		// Bundle 1 / Fix 6: collapse every failure mode here into 401
		// bad_credentials. The pre-bundle handler emitted 429 +
		// Retry-After when Verify returned factor_locked, which let an
		// attacker probe lockout state per-username. We also burn an
		// argon2id dummy when the underlying error short-circuited
		// before argon2 ran (ErrPasswordNotSet, factor_locked) so the
		// wall-clock cost remains constant across all four failure
		// modes. Lockout is still enforced server-side; only the
		// response is collapsed.
		ae := authn.AsAuthError(err)
		isFactorLocked := ae != nil && ae.Code == "factor_locked"
		hashErr := err
		if errors.Is(err, password.ErrPasswordNotSet) || isFactorLocked {
			hashErr = s.passwordStore.VerifyAgainstDummy(r.Context(), body.Password)
		}
		// password.ErrPasswordIncorrect already ran argon2id in Verify, so
		// no dummy burn needed; password.ErrBusy means Verify's hash found
		// no slot. Any other error — no extra burn; fall through to
		// bad_credentials.
		writePasswordBeginFailure(w, hashErr)
		return
	}

	token, err := newCeremonyToken()
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	payload, _ := json.Marshal(partialSession{
		AccountID:       acct.ID,
		FactorCompleted: "password",
		IssuedAt:        time.Now().UTC(),
		Remember:        body.Remember,
	})
	if err := s.kvStore.SetEx(r.Context(), partialSessionKey(token), string(payload), s.config.Auth.PartialSessionTTL); err != nil {
		writeAuthErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"partial_session_token": token})
}

// POST /api/prohibitorum/auth/totp/verify
func (s *Server) handleTOTPVerifyHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PartialSessionToken string `json:"partial_session_token"`
		Code                string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PartialSessionToken == "" || body.Code == "" {
		writeAuthErr(w, authn.ErrPartialSessionInvalid())
		return
	}
	if s.partialSessionAtCap(r, body.PartialSessionToken) {
		writeAuthErr(w, authn.ErrAccountLimitReached())
		return
	}
	partial, err := s.consumePartialSession(r.Context(), body.PartialSessionToken)
	if err != nil {
		writeAuthErr(w, authn.ErrPartialSessionInvalid())
		return
	}
	// Bind the token to its recorded first factor: step-2 proceeds only for a
	// partial session that completed the password factor, so a future writer
	// minting a token for a weaker/different first factor cannot complete MFA
	// here. Today password/begin is the sole writer (always sets "password"), so
	// this is a self-validating invariant rather than a live exploit fix (audit
	// WACER-2).
	if partial.FactorCompleted != "password" {
		writeAuthErr(w, authn.ErrPartialSessionInvalid())
		return
	}
	// Re-check account state after consuming the partial-session token. An
	// admin disabling the account between step-1 (/begin) and step-2
	// (/verify) must prevent session issuance. Pre-bundle we trusted the
	// /begin disabled check; that left a window in which a disabled account
	// could still complete login. partial_session_invalid (not
	// account_disabled) — the partial token's underlying state changed, and
	// the spec D3 enumeration guard at /begin doesn't apply here (the
	// caller already proved password possession in step 1).
	if acct, err := s.accountLookupQ().GetAccountByID(r.Context(), partial.AccountID); err != nil || acct.Disabled {
		writeAuthErr(w, authn.ErrPartialSessionInvalid())
		return
	}
	if _, err := s.totpStore.Verify(r.Context(), partial.AccountID, body.Code); err != nil {
		if ae := authn.AsAuthError(err); ae != nil {
			writeAuthErr(w, ae)
			return
		}
		// Sentinel errors (ErrTOTPInvalidCode, ErrTOTPReplay, ErrTOTPNotSet) →
		// collapse to bad_credentials so step-2 doesn't leak factor state.
		writeAuthErr(w, authn.ErrBadCredentials())
		return
	}
	s.issueSessionAndSetCookie(w, r, partial.AccountID, []string{"pwd", "otp", "mfa"}, partial.Remember)
}

// POST /api/prohibitorum/auth/recovery-code/verify
//
// A recovery code can either complete login directly or atomically replace the
// authenticator and recovery-code batch. The partial session is consumed before
// credential validation in both modes, so every attempt is single-use.
func (s *Server) handleRecoveryCodeVerifyHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PartialSessionToken string `json:"partial_session_token"`
		Code                string `json:"code"`
		ResetAuthenticator  bool   `json:"reset_authenticator"`
		TOTPSecretBase32    string `json:"totp_secret_base32,omitempty"`
		TOTPCode            string `json:"totp_code,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PartialSessionToken == "" || body.Code == "" {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	hasSecret := body.TOTPSecretBase32 != ""
	hasCode := body.TOTPCode != ""
	if (body.ResetAuthenticator && (!hasSecret || !hasCode)) || (!body.ResetAuthenticator && (hasSecret || hasCode)) {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}

	if s.partialSessionAtCap(r, body.PartialSessionToken) {
		writeAuthErr(w, authn.ErrAccountLimitReached())
		return
	}
	partial, err := s.consumePartialSession(r.Context(), body.PartialSessionToken)
	if err != nil || partial.FactorCompleted != "password" {
		writeAuthErr(w, authn.ErrPartialSessionInvalid())
		return
	}
	acct, err := s.accountLookupQ().GetAccountByID(r.Context(), partial.AccountID)
	if err != nil || acct.Disabled {
		writeAuthErr(w, authn.ErrPartialSessionInvalid())
		return
	}
	if me := s.maintenanceLockout(r.Context(), acct.ID); me != nil {
		writeAuthErr(w, me)
		return
	}

	matchedRecovery, attempt, err := s.totpStore.MatchRecoveryCode(r.Context(), acct.ID, body.Code)
	if err != nil {
		if ae := authn.AsAuthError(err); ae != nil {
			writeAuthErr(w, ae)
			return
		}
		writeAuthErr(w, authn.ErrBadCredentials())
		return
	}
	// The code matched. Until its use commits, any exit that is not a lost
	// race gives the charge back: the code itself was right.
	settled := false
	defer func() {
		if !settled {
			attempt.NotChecked(r.Context())
		}
	}()
	var matchedStep int64
	if body.ResetAuthenticator {
		var ok bool
		matchedStep, ok = s.totpStore.VerifyCandidateSecret(body.TOTPSecretBase32, body.TOTPCode)
		if !ok {
			writeAuthErr(w, authn.ErrBadCredentials())
			return
		}
	}

	tx, err := s.beginEnrollmentTx(r.Context())
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	defer tx.Rollback(r.Context()) //nolint:errcheck
	qtx := tx.Queries()
	lockedAccount, err := qtx.GetAccountByIDForUpdate(r.Context(), acct.ID)
	if err != nil || lockedAccount.Disabled {
		writeAuthErr(w, authn.ErrPartialSessionInvalid())
		return
	}
	oldRecovery, err := qtx.ListRecoveryCodesByAccount(r.Context(), acct.ID)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	if err := s.totpStore.ConsumeRecoveryCodeForTx(r.Context(), qtx, matchedRecovery.ID, "", s.clientIP.IP(r)); err != nil {
		if errors.Is(err, totp.ErrRecoveryCodeInvalid) {
			settled = true
			s.totpStore.RecordRecoveryCodeFailure(r.Context(), acct.ID, attempt)
			writeAuthErr(w, authn.ErrBadCredentials())
			return
		}
		writeAuthErr(w, err)
		return
	}

	var recoveryCodes []string
	if body.ResetAuthenticator {
		recoveryCodes, err = s.totpStore.EnrollConfirmedForTx(r.Context(), qtx, acct.ID, body.TOTPSecretBase32, matchedStep)
		if err != nil {
			writeAuthErr(w, err)
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeAuthErr(w, err)
		return
	}

	settled = true
	s.totpStore.RecordRecoveryCodeUse(r.Context(), acct.ID, attempt)
	if body.ResetAuthenticator {
		audit.RecordOrLog(r.Context(), s.Audit, audit.Record{AccountID: &acct.ID, Factor: audit.FactorTOTP, Event: audit.EventRevoke, Detail: map[string]any{"reason": "recovery"}})
		for range oldRecovery {
			audit.RecordOrLog(r.Context(), s.Audit, audit.Record{AccountID: &acct.ID, Factor: audit.FactorRecoveryCode, Event: audit.EventRevoke, Detail: map[string]any{"reason": "recovery"}})
		}
		audit.RecordOrLog(r.Context(), s.Audit, audit.Record{AccountID: &acct.ID, Factor: audit.FactorTOTP, Event: audit.EventRegister})
		for range recoveryCodes {
			audit.RecordOrLog(r.Context(), s.Audit, audit.Record{AccountID: &acct.ID, Factor: audit.FactorRecoveryCode, Event: audit.EventRegister})
		}
	}

	// Signing in with a recovery code is recovering the account: the sessions
	// it had are ended before the new one starts (PHB-233).
	_, _ = s.signOutAccountSessions(r.Context(), acct.ID, "", "recovery_sign_in")

	amr := []string{"pwd", "recovery_code", "mfa"}
	if body.ResetAuthenticator {
		amr = []string{"pwd", "otp", "mfa"}
	}
	returnTo := r.URL.Query().Get("return_to")
	if _, err := s.issueBrowserSession(w, r, sessstore.AttachParams{AccountID: acct.ID, AMR: amr, Remember: partial.Remember}, returnTo); err != nil {
		writeAuthErr(w, err)
		return
	}
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{AccountID: &acct.ID, Factor: audit.FactorSession, Event: audit.EventSessionStart, Detail: map[string]any{"via": "recovery"}})
	result := s.loginResult(r, acct.ID, returnTo)
	w.Header().Set("Content-Type", "application/json")
	if body.ResetAuthenticator {
		_ = json.NewEncoder(w).Encode(map[string]any{"redirect": result.Redirect, "account": result.Account, "recovery_codes": recoveryCodes})
		return
	}
	_ = json.NewEncoder(w).Encode(result)
}

// partialSessionAtCap reports, without consuming the partial session, that
// its account could not be signed in on this browser: the cap is checked
// before the one-time code (and a recovery code's replacement credentials)
// is spent, so the reader can sign an account out and retry the same step.
func (s *Server) partialSessionAtCap(r *http.Request, token string) bool {
	raw, err := s.kvStore.Get(r.Context(), partialSessionKey(token))
	if err != nil {
		return false
	}
	var ps partialSession
	if json.Unmarshal([]byte(raw), &ps) != nil {
		return false
	}
	return !s.canSignIn(r, ps.AccountID)
}

// consumePartialSession atomically retrieves and removes the KV entry via
// the store's Pop primitive. Single-use is enforced by the store itself —
// the pre-bundle Get-then-Del raced under concurrency, letting two callers
// observe the same value before either Del fired. Pop closes that gap:
// only one concurrent caller sees the value; the rest get ErrKeyNotFound.
// Returns the deserialized partial-session payload or an error if the
// token is missing / expired / already consumed.
func (s *Server) consumePartialSession(ctx context.Context, token string) (*partialSession, error) {
	raw, err := s.kvStore.Pop(ctx, partialSessionKey(token))
	if err != nil {
		return nil, err
	}
	var ps partialSession
	if err := json.Unmarshal([]byte(raw), &ps); err != nil {
		return nil, err
	}
	return &ps, nil
}

// accountLookupQ returns the query surface for the post-partial-session
// disabled re-check. Falls back to s.queries when no test override is
// installed (production path).
func (s *Server) accountLookupQ() accountLookupQueries {
	if s.accountLookup != nil {
		return s.accountLookup
	}
	return s.queries
}

// issueSessionAndSetCookie issues a real session, sets the session cookie, and
// responds with a server-validated LoginResult{Redirect} body (mirroring
// consent), so the SPA navigates to a server-owned redirect rather than a
// client-supplied one. The redirect is validated from the "return_to" query
// parameter via validateReturnTo; unsafe or absent values fall back to "/".
func (s *Server) issueSessionAndSetCookie(w http.ResponseWriter, r *http.Request, accountID int32, amr []string, remember bool) {
	if me := s.maintenanceLockout(r.Context(), accountID); me != nil {
		writeAuthErr(w, me)
		return
	}
	returnTo := r.URL.Query().Get("return_to")
	if _, err := s.issueBrowserSession(w, r, sessstore.AttachParams{AccountID: accountID, AMR: amr, Remember: remember}, returnTo); err != nil {
		writeAuthErr(w, err)
		return
	}
	audit.RecordOrLog(r.Context(), s.Audit, audit.Record{
		AccountID: &accountID,
		Factor:    audit.FactorSession,
		Event:     audit.EventSessionStart,
		Detail:    map[string]any{"via": "password_totp"},
	})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.loginResult(r, accountID, returnTo))
}
