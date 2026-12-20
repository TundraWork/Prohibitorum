# Audit — OAuth 2.1 / OIDC / WebAuthn / SAML / NIST best-practice checklist

Current codebase vs. authoritative standards. Status labels:

- **✅** — implemented end-to-end (code enforces it today)
- **✅ schema** — DB column/table exists; no Go path reads/writes it yet
- **✅ design** — locked in spec; no schema or code yet
- **✅ stub** — handler mounted; returns 501 or partial output
- **⚠️ deferred** — intentional omission
- **❌ gap** — unfinished; needs work
- **❌ explicitly forbidden** — the standard forbids this (NIST §3.1.1.2 etc.)

A bare **✅** may still be schema-only — read the Notes column; suffix labels qualify the implementation depth.

Known operational caveats:

- In-process rate limiter (multi-replica multiplier — mitigate via LB affinity or external WAF).
- AES-GCM DEK rotation budget (out of reach for any realistic deployment; batch sweep tool unscheduled).
- OIDC `auth_time` semantics: id_token `auth_time` is `session.auth_time` — the original authentication moment, not the last sudo step-up.
- Password breach-list check (NIST SHALL gap, deferred; viable approaches named).
- `auth_throttle` shared across login + sudo (intentional defense-in-depth; documented for operator visibility).

---

## WebAuthn (W3C Level 3)

| Item | Status | Notes / source |
|---|---|---|
| `ResidentKey=Required` (discoverable) | ✅ | `pkg/credential/webauthn` |
| `UserVerification=Required` at register and login | ✅ | `pkg/credential/webauthn` `RegistrationOptions` / `LoginOptions`; a presence-only (UV=0) assertion is rejected |
| `AttestationPreference=PreferNoAttestation` | ✅ | No fingerprinting |
| `excludeCredentials` on add-passkey | ✅ | `handle_me.go` |
| Sign-count clone detection → `clone_warning_at` | ✅ | `webauthn_credential.clone_warning_at` |
| `user_handle` persisted (L3 §4) | ✅ | `webauthn_credential.user_handle` indexed |
| `cose_alg` persisted | ✅ | extracted from COSE_Key CBOR by `pkg/credential/webauthn.COSEAlg`; written at both insert sites (`handle_enrollment.go`, `handle_me.go`) |
| `uv_initialized` persisted (L3 §4) | ✅ | `webauthn_credential.uv_initialized` |
| `backup_eligible` / `backup_state` persisted | ✅ | `webauthn_credential.backup_eligible/state` |
| Full attestation-object retention for MDS3 validation | ⚠️ deferred | optional hardening |
| `created_via` provenance (registration / add / recovery) | ⚠️ deferred | optional hardening |

## Password (NIST SP 800-63B-4 draft)

| Item | Status | Notes / source |
|---|---|---|
| argon2id PHC string at rest (self-describing params) | ✅ | `password_credential.hash` carries `$argon2id$v=19$…` |
| Per-row salt embedded in PHC | ✅ | argon2id PHC format; salt visible in the stored hash |
| `password_changed_at` distinct from `updated_at` | ✅ | written by `handle_me_password.go` on every set |
| Configurable params (`PasswordHashParams`) with re-hash on verify | ✅ | configx defaults `m=65536KiB, t=3, p=1` (OWASP current); re-hash branch in `pkg/credential/password.Verify` unit-tested |
| Persistent failed-attempt counter (cross-restart) | ✅ | `auth_throttle (account_id, factor='password', bucket)`; a browser the account signed in on has its own bucket |
| Verify endpoint with throttle enforcement | ✅ | `/auth/password/begin` + `/auth/totp/verify`; each attempt is reserved before the check; a lock reads as `401 bad_credentials` at password begin and `429` + Retry-After at the TOTP / recovery-code step |
| Username-enumeration defense (dummy argon2id verify on missing account) | ✅ | `pkg/credential/password.VerifyAgainstDummy` runs argon2id at store's current params; unit-tested in `handle_auth_password_test.go`. Params-upgrade timing-variance caveat documented on the function — old rows take longer until next rehash |
| Disabled-account rejected at `/auth/password/begin` after dummy verify | ✅ | `handle_auth_password.go`; unit-tested |
| Breach-corpus check (k-anonymity-style) on set | ⚠️ deferred | NIST §5.1.1.2 SHALL gap; viable approaches (HIBP k-anonymity + static blocklist) named |
| Periodic rotation forced | ❌ explicitly forbidden | NIST §3.1.1.2 — do not add |
| Password history | ❌ explicitly forbidden | NIST §3.1.1.2 — do not add |
| Composition rules (uppercase / digit / symbol) | ❌ explicitly forbidden | NIST §3.1.1.2 — do not add |
| No email channel for reset; admin enrollment-token only | ✅ design | enrollment intent `reset` |

## Account emails

| Requirement | Status | Evidence |
|---|---|---|
| Verification code is 6 digits from `crypto/rand`, 15-minute TTL, max 5 attempts, hashed at rest in KV | ✅ | `pkg/account/email/codes.go`; consumed via `CompareAndDelete` (single winner) |
| Send limits: 60s per-address cooldown, 10/hour per account, 5/hour per address (cross-account), 5/min per admin for test mails | ✅ | `pkg/account/email/limits.go` (ulule/limiter, memory or shared-Redis store) |
| **No rate-limit key contains an IP** | ✅ | keys are account id, email id, lower(address), admin id only |
| Primary must be verified and belongs to its account (composite FK) | ✅ | write layer `SetPrimary`; `account_primary_email_fk`; migration test |
| Verified addresses unique across accounts; unverified copies coexist | ✅ | partial unique index `account_email_verified_address_uidx`; migration test |
| Verification of an address another account holds reveals nothing (`email_unavailable`) | ✅ | `mapEmailRuleError`; handler tests assert no details |
| All email mutations audited (`factor=email`: register/revoke/verification_sent/verified/primary_changed/fail), codes never in audit | ✅ | `pkg/server/handle_me_emails.go`, `handle_admin_account_emails.go`, federation `absorbUpstream` |
| Mail is only verification codes + admin test mail; never a session/credential channel | ✅ | `pkg/mail` has no other callers |
| Address syntax RFC 5322 (`net/mail`), domain via IDNA `Lookup`, 254-byte cap | ✅ | `ValidateAddress`; no custom syntax rules |

## TOTP (RFC 6238 / RFC 4226)

| Item | Status | Notes / source |
|---|---|---|
| Secret entropy ≥ 160 bits | ✅ | dashboard generates 20 random bytes and encodes them as 32-character unpadded RFC 4648 Base32 |
| AES-256-GCM at rest | ✅ | `secret_enc` + `secret_nonce` on enrollment; decrypts on verify. Decrypt failure collapses to `ErrTOTPCorrupt` so `/me/totp/verify` doesn't leak GCM auth-failure detail; server-side `credential_event` keeps `event=fail, detail.reason=decrypt_failed` |
| Versioned DEK (`key_version` per row) | ✅ | candidate secrets are encrypted when the combined verify transaction persists them |
| AAD bound to row identity (`'totp:'||account_id||':'||key_version`) | ✅ | verify fails GCM auth if AAD differs between encrypt/decrypt |
| Per-row nonce (12 bytes from `crypto/rand`) | ✅ | `totp_credential.secret_nonce`; written on enrollment, consumed on verify |
| 30-second period, 6 digits | ✅ | RFC 6238 verify |
| SHA1 default (Google Authenticator interop) | ✅ | HMAC-SHA1 |
| ±1 period drift tolerance | ✅ | `configx.TOTP.DriftSteps=1`; `Verify` checks T-1/T/T+1; unit-tested |
| `last_step` defeats same-step replay (RFC 6238 §5.2) | ✅ | server rejects a same-step replay |
| `confirmed_at` gates the credential until first verify | ✅ | `confirmed_at IS NOT NULL` after `/me/totp/verify` |
| Persistent throttle (RFC 4226 §7.3) | ✅ | wrong codes drive `auth_throttle.failed_attempts` to lockout (`locked_until>now`) → 429 |
| Exponential backoff schedule `[0,0,1s,2s,...,15m]` | ✅ | `pkg/authn/throttle`; schedule unit-tested |
| TOTP issuer / label format in QR codes | ✅ | dashboard builds `otpauth://totp/{Issuer}:{username}?secret=…&issuer=…` from public config |
| Single TOTP credential per account | ✅ | exactly 1 row in `totp_credential` |

## Recovery codes

| Item | Status | Notes / source |
|---|---|---|
| argon2id PHC at rest, per-row salt | ✅ | `recovery_code.hash` populated by `/me/totp/verify` and `/me/recovery-codes/regenerate` |
| Single-use (`used_at` enforced) | ✅ | enforced on `/auth/recovery-code/verify` |
| Shown exactly once at enrollment | ✅ | combined setup/reset responses and `/me/recovery-codes/regenerate` return cleartext once; server never persists it |
| Redemption context captured (session id, IP) | ✅ | `used_session_id` + `used_ip` written by the consume query |
| Mint count: 10 per account | ✅ | 10 at enrollment, 10 fresh post-ceremony, 10 on regenerate |
| Recovery code is not a sudo factor | ✅ | `/auth/recovery-code/verify` handles login recovery; recovery_code is not surfaced or accepted at `/me/sudo/*` |
| Recovery codes redeemable independently of TOTP | ✅ | after `/auth/password/begin`, recovery verification can issue a session without replacing the authenticator |
| Code redemption logic | ✅ | `pkg/credential/totp.VerifyRecoveryCode` |
| 80-bit entropy, formatted `XXXX-XXXX-XXXX-XXXX` | ✅ | `pkg/credential/totp.GenerateRecoveryCodes` |
| Regeneration invalidates the prior set | ✅ | regeneration and optional recovery reset replace the prior set atomically |

## Recovery flow

| Item | Status | Notes / source |
|---|---|---|
| Direct recovery issues a session | ✅ | valid password partial token + recovery code produces a session with recovery-code AMR |
| Optional authenticator reset is atomic | ✅ | recovery-code consumption, TOTP replacement, and recovery-code replacement share one transaction |
| Failed replacement preserves credentials | ✅ | invalid TOTP candidates and transaction failures leave the current TOTP and recovery-code batch unchanged |
| Concurrent code consumption has one winner | ✅ | conditional `ConsumeRecoveryCode` reports a lost race as invalid credentials |
| Infrastructure failures are not credential failures | ✅ | consume database errors return 500 without increasing the recovery-code throttle or emitting a failure event |
| recovery_code NOT a sudo factor | ✅ | both surfaces reject it (methods list + dispatch); `handle_sudo.go` package doc captures the NIST §5.2 rationale |

## Upstream OIDC federation (OIDC Core / RFC 9700)

| Item | Status | Notes / source |
|---|---|---|
| Per-IdP `upstream_idp` row with issuer + client + scopes | ✅ schema | `upstream_idp`; model in `pkg/db/models.go` |
| Client secret AES-GCM encrypted with versioned DEK | ✅ | `pkg/federation/oidc/secret.go`; sealed via `oidc.SealClientSecret` |
| AAD bound to row identity (`'upstream_idp:'||id||':'||key_version`) | ✅ | `secret.go` AAD format; unit tests in `secret_test.go` incl. cross-row-paste rejection |
| JWT alg allowlist (RS256/ES256/EdDSA only; `HS256`/`none` rejected) | ✅ | `client.go` `DefaultAllowedAlgs()`; library-level + post-decode re-check |
| Three provisioning modes (`auto_provision` / `invite_only` / `link_only`) | ✅ | `auto_provision`, `link_only`, `invite_only` all exercised end-to-end |
| `auto_provision` gated by `require_verified_email` + `allowed_domains` + username collision | ✅ | `modes.go` `applyAutoProvision`; email_not_verified + username_collision rejections |
| `invite_only` mode end-to-end (token-bearing redemption) | ✅ | `modes.go` `applyInviteOnly` + `federation.go` `BeginInviteRedemption` + `handle_invite_federation.go`; `/start-federation` → `/authorize` → callback → 302 `/me`; writes `enrollment.consumed_at`, account + identity rows, `credential_event[register reason=invite_only_redemption]` |
| `invite_only` rejects consumed token | ✅ | re-driving a consumed token → 403 `invite_required` pre-flight (no upstream hop); `failNoAccount("invite_already_consumed")` audited |
| `invite_only` rejects expired token | ✅ | expired token → 403 `invite_required`; `failNoAccount("invite_expired")` audited |
| Invite redemption is single atomic transaction (consume+account+identity+audit) | ✅ | `modes.go` `applyInviteOnly` wraps via `runInviteTx`; `server.go` passes `pgxpool`. Audit `Writer` is tx-scoped (`audit.NewWriter(qtx)`) so `credential_event.account_id` FK resolves against the just-inserted account, and rollback reverts audit |
| `account_identity` keyed on `(upstream_iss, upstream_sub)` (OIDC Core §2) | ✅ | UNIQUE constraint; insertion + ownership asserted |
| Federation state snapshots `expected_iss` + `expected_token_endpoint` | ✅ | `federation.go` populates `ExpectedIss`; library uses it on `client.Exchange` (mix-up resistance) |
| Single-use federation state via atomic Pop | ✅ | `federation.go` `kvStore.Pop(LoginKey(stateToken))`; unit-tested |
| Cross-namespace defense (LoginKey != LinkKey) | ✅ | `federation.go`; unit-tested — a `LoginKey`-stashed state can't be redeemed via the link callback |
| RFC 9207 `iss` callback param validated against `state.ExpectedIss` | ✅ | `federation.go` HandleCallback + LinkCallback; unit-tested |
| Strict issuer + audience + nonce validation on upstream ID token | ✅ | `client.go` via `zitadel/oidc/v3`; nonce threaded via context-key |
| Disabled-account re-check after Resolve | ✅ | `federation.go` returns `authn.ErrBadCredentials()` (enumeration-safe, same path as password login) |
| `email_verified` gating per IdP (`require_verified_email` column) | ✅ | `modes.go` `applyAutoProvision` email_verified gate |
| AMR pass-through from upstream + backfill to `["federated"]` when omitted | ✅ | `handle_federation.go`. RFC 8176 §2 lists `federated` as a registered AMR value — backfilling is compliant. The local session array is never empty |
| Per-IdP claim-name overrides (`username_claim` / `display_name_claim` / `email_claim`) | ✅ | `modes.go` (applyAutoProvision, syncClaims drift, applyInviteOnly email) + `federation.go` (LinkCallback email) all route through `ClaimString(tokens.Raw, idp.<Claim>)`. Override coverage in `modes_test.go`. Schema defaults match OIDC standard claim names (`preferred_username`/`name`/`email`) |
| RP flow implementation (BeginLogin / HandleCallback / LinkBegin / LinkCallback) | ✅ | `federation.go` |
| Local-username collision policy on JIT auto-provision | ✅ | `modes.go` `applyAutoProvision` collision check |
| Concurrent-callback 23505 mapping (auto_provision + invite_only) | ✅ | both apply paths share `runProvisionTx`; unique-violation on `account.username` → `ErrUsernameCollision`; on `(upstream_iss, upstream_sub)` → `ErrInviteRequired` (anti-enumeration parity with `link_conflict`). Rollback un-does the partial account. `modes.go`. Unit-tested |
| Federation-bound invites reject WebAuthn enrollment path | ✅ | `/enrollments/{token}/register/{begin,complete}` reject an invite whose `expected_upstream_idp_slug` is set and carries no matching identity snapshot. `handle_enrollment.go` begin guard + complete belt-and-suspenders; returns `ErrEnrollmentFederationRequired()` forcing `/start-federation` |
| Provider sign-in switch enforced at begin and verify | ✅ | `BeginPublic`/`VerifyFlow` refuse a provider with `allow_sign_in` off (`federation_sign_in_disabled`, audited `reason=sign_in_disabled`); sign-in usability SQL (`CountUsableSignInFederation`, access facts) follows `allow_sign_in` |
| Verify-then-create invitation | ✅ | `resolver.go` `attachInviteIdentity` stores the verified snapshot on the invite (audit `enrollment`/`identity_verified` with `require_local_reason`) and `handle_enrollment*.go` create account + credential + confirmed identity in one transaction, consuming the invite only then |
| `expected_token_endpoint` snapshot validated at callback | ✅ | FedState snapshots `TokenEndpoint` at BeginLogin; `federation.go` HandleCallback + LinkCallback reject when live discovery drifts. Audited `reason=token_endpoint_drift`. RFC 9700 §4.4.2.1 mix-up defense |
| Link-flow session-swap defense | ✅ | `federation.go` LinkCallback `state.LinkingAccountID` must equal current session's account; unit-tested |
| Last-sign-in-method check on unlink | ✅ | `handle_me_identities.go` `handleMeIdentitiesUnlinkHTTP` last-method via `authn.AvailableMethods`; unit-tested |
| Foreign / already-deleted unlink target returns 404 (no audit) | ✅ | `DeleteAccountIdentity` is `:one` with `RETURNING id`; `handle_me_identities.go` maps `pgx.ErrNoRows` → `ErrCredentialNotFound` (404) and skips audit. Prevents audit-log pollution from no-op foreign unlinks |
| Refresh-token storage for upstream tokens | ❌ gap | not implemented; federated users re-authenticate via `/login` each time. Revisit if `/me` ever needs out-of-band upstream profile refresh |

## OIDC OP downstream (RFC 6749 / OIDC Core / RFC 9068 / RFC 9700 / RFC 9207 / RFC 8414 / RFC 7636 / RFC 7009 / RFC 7662 / RP-Initiated Logout 1.0)

| Item | Status | Notes / source |
|---|---|---|
| Authorization Code + PKCE only | ✅ | `response_type=code` only; PKCE S256 enforced at `/oauth/authorize`; PKCE mismatch → invalid_grant; a `code_verifier` for a code issued without `code_challenge` → invalid_grant (PKCE downgrade, RFC 9700 §2.1.1) |
| PKCE required for public clients; confidential by default with per-client opt-out | ✅ | `/oauth/authorize` enforces `require_pkce OR client_auth_method <> 'none'`; a relaxed confidential client (`require_pkce=false`, explicit operator opt-in via CLI `--require-pkce=false` / admin API `requirePkce:false`) may authorize without a `code_challenge`; a DB CHECK (`oidc_client_public_requires_pkce_check`) blocks `false` for public clients; create-time validation refuses the same combination; mismatch still rejected |
| `code_challenge_method` allowlist rejects `plain` | ✅ | `plain` excluded ENTIRELY by a DB CHECK on `oidc_client.allowed_code_challenge_methods`; `/oauth/authorize` consults per-client `require_pkce` + `allowed_code_challenge_methods`. `code_challenge_method=plain` → redirect `error=invalid_request` |
| `redirect_uri` exact-match (no wildcards) | ✅ | exact-match against `oidc_client.redirect_uris`, except that a registered `http` URI on a loopback IP literal (`127.0.0.0/8`, `[::1]`) matches on any port (RFC 8252 §7.3); unregistered `redirect_uri` → DIRECT 400 (no redirect to the bad URI). Registration refuses a relative URI, a fragment, user information, a wildcard host and `javascript:`/`data:`-style schemes, for `redirect_uris` and `post_logout_redirect_uris` alike |
| Authorization request parameters | ✅ | a parameter sent twice → DIRECT 400 (RFC 6749 §3.1); `request` / `request_uri` → `request_not_supported` / `request_uri_not_supported` (OIDC Core §6); discovery publishes `request_parameter_supported: false`, `request_uri_parameter_supported: false`, `response_modes_supported: ["query"]` |
| `post_logout_redirect_uris` exact-match list | ✅ | `/oidc/logout` exact-matches; redirects to the registered URI with `state` echoed |
| Single-use authorization codes with replay revocation | ✅ | code is KV `Pop`-consumed and marked used at once with its access token's `jti`; a replay → that `jti` into `revoked_jti`, family revoke, `code_replay` audit (RFC 9700 §4.2.4), with or without `offline_access` |
| `iss` parameter in authorization response (RFC 9207) | ✅ | discovery `authorization_response_iss_parameter_supported:true`; `iss` on the 302 |
| Discovery doc (RFC 8414 / OIDC Core) | ✅ | `/.well-known/openid-configuration` serves the live OP surface (introspection/revocation/end_session, `scopes_supported` incl `offline_access`, `code_challenge_methods_supported [S256]`, `token_endpoint_auth_methods_supported [client_secret_basic,client_secret_post,none]`); `claims_supported` lists `sub/iss/aud/exp/iat/nonce/auth_time/amr/acr/sid/at_hash/username/displayName/role/attributes`. `oidc.go` |
| JWKS endpoint | ✅ | `/oauth/jwks` serves active+cached signing keys as RFC 7517 RSA JWKs; every verify resolves by `kid` |
| ID token signed with asymmetric alg | ✅ | RS256; id_token signature verifies against JWKS |
| `alg: none` rejected | ✅ | verify resolves keys by `kid` and parses with `[]SignatureAlgorithm{RS256}` only; `alg:none`/wrong-alg reject unit-tested in `jwt_test.go` |
| ID token claims: signature, `iss`, `aud`, `exp`, `nonce` validated | ✅ | `iss`, `aud`, `sub`, `nonce` validated after JWKS signature verification |
| ID token `auth_time` claim (OIDC Core §2) | ✅ | sourced from `session.auth_time`; the creation time of the token for a personal access token sign-in |
| ID token `amr` / `acr` claims | ✅ | `amr` from `session.amr` (WebAuthn → `["hwk"]`); `["pat"]` for a personal access token, which has no session and no `acr`. `acr` is emitted when present on the session (reserved/sparse today) |
| ID token `azp` when `aud` is multi-valued | ✅ | single-client → `aud` single-valued, `azp` not emitted |
| ID token `at_hash` (defense in depth) | ✅ | left-half SHA-256 of the access token |
| `sid` claim sourced from `session.id` | ✅ | omitted for a personal access token sign-in, which has no session; `/oidc/logout` revokes exactly that `sid`'s session when the requesting browser holds it (`/me` → 401) |
| RFC 9068 access token `typ: at+jwt` | ✅ | the access token's JOSE `typ` is `at+jwt` |
| RFC 9068 required claims (`iss`, `sub`, `aud`, `exp`, `iat`, `jti`, `client_id`, `scope`) | ✅ | `jti` present; `client_id`/`sub`/`scope` confirmed via introspection |
| `jti` revocation via denylist | ✅ | revoking an access token → introspect `active:false` + a `revoked_jti` row |
| Refresh tokens single-use rotation + reuse detection | ✅ | rotation (new ≠ old); superseded-token replay → `invalid_grant`; family revocation on reuse |
| Refresh tokens stored server-side (opaque) | ✅ | KV-backed opaque tokens; rotation/reuse observable only because the family record is server-side |
| Access tokens short-lived (≤ 15 min) | ✅ | `configx.OIDC.AccessTokenTTL` default 10m |
| Refresh tokens 30 day default | ✅ | `configx.OIDC.RefreshTokenTTL` |
| `offline_access` scope gates refresh issuance (OIDC Core §11) | ✅ | requesting `offline_access` yields a refresh token |
| argon2id hashing for `client_secret_hash` | ✅ | `oidc-client create` argon2id-hashes the secret (printed once); wrong secret → 401 `invalid_client`, correct secret verifies against the stored hash |
| `client_auth_method` (`client_secret` default, `none` for public) | ✅ | The column records confidential vs public, not a channel. A confidential client is authenticated through `client_secret_basic` OR `client_secret_post`, both unit-tested, with Basic credentials decoded per RFC 6749 §2.3.1; `none` still rejects every credential |
| `subject_type` (`public` / `pairwise`) | ✅ schema | `oidc_client.subject_type` |
| `logo_uri` / `tos_uri` / `policy_uri` | ✅ schema | `oidc_client` columns |
| Token introspection (RFC 7662) — `active`, `sub`, `scope`, `client_id`, `exp` | ✅ | `/oauth/introspect` client-authenticated, per-client ownership; `active:true` + `token_type:access_token` + `client_id` + `sub`; revoked → `active:false` |
| Introspection requires a confidential client; public clients rejected | ✅ | RFC 7662 §2.1 — a public (`none`-auth) client → `invalid_client` (401); confidential introspect of own → `active:true`; public `/oauth/revoke` of own → 200 (RFC 7009 unchanged) |
| Token revocation (RFC 7009) | ✅ | `/oauth/revoke` client-authenticated, per-client ownership, always 200; access → `revoked_jti` denylist, refresh → family revoke; outstanding access tokens self-expire ≤ `AccessTokenTTL` |
| Pushed Authorization Requests (PAR, RFC 9126) | ⚠️ conditional | not needed for first-party; add only if a low-trust client requires it |
| JAR (RFC 9101) | ⚠️ conditional | same |
| DPoP (RFC 9449) sender-constrained tokens | ⚠️ conditional | bearer is fine for first-party; add for a low-trust client |
| mTLS (RFC 8705) | ⚠️ conditional | bearer is fine for first-party; add for a low-trust client |
| Dynamic client registration (RFC 7591) | ⚠️ out of scope | first-party static config (`architecture.md` → Out of scope) |
| Pairwise sub identifiers | ⚠️ conditional | `subject_type='pairwise'` column reserved; only if RP correlation-resistance is needed |
| Encrypted ID tokens (JWE) | ⚠️ deferred | TLS provides wire confidentiality |
| RP-Initiated Logout 1.0 | ✅ | `/oidc/logout` validates `id_token_hint` sig + `iss` (tolerates expiry), revokes the `sid`'s session only when the requesting browser holds it (a hint alone ends nothing, RP-Initiated Logout §6), exact-match `post_logout_redirect_uri`; 302 + `state`; `sid` session revoked → `/me` 401 |
| `prompt=login` forced re-auth | ✅ | full fresh re-login + single-use KV nonce (`pkg/authn` `DemandReauth`/`ConsumeReauth`, prefix `oidc:reauth:`). A stale session does NOT issue (its `auth_time` predates the demand); a fresh login + nonce issues |
| `max_age` forced re-auth | ✅ | `max_age=0` always demands (bounces even a just-minted session); a large `max_age` is satisfied by a recent session |
| `prompt=none` + re-auth demand → `login_required` | ✅ | no bounce — redirect carrying `error=login_required` (`prompt=login`+`none` → `invalid_request` is unit-tested) |
| Front-channel / back-channel logout | ⚠️ deferred | multi-RP coordinated sign-out; IdP-local logout ships |
| Mix-up attack resistance | ✅ | `iss` param (RFC 9207) at `/authorize` + federation state snapshots |
| Refresh-token family forensics table | ⚠️ deferred | KV-only — reuse-detection + family revocation work end-to-end without a forensics table |
| Rate limit on `/oauth/authorize` and `/oauth/token` | ✅ (per-identity, NOT per-IP) | INTENTIONAL policy: `/authorize` keyed per `account_id`; `/token` per `client_id`, after client authentication; `/userinfo` per `sub` (keys `oidc:authorize:acct:<id>`, `oidc:token:client:<id>`, `oidc:userinfo:sub:<sub>`). `/introspect` and `/revoke` are not rate-limited. The argon2id that client authentication runs on all three client endpoints, before any client is known, is bounded by the argon2id concurrency limit instead (busy → `503 temporarily_unavailable`, `Retry-After: 1`, not audited). Reuses the account/session limiter. Not IP-keyed (client IP untrustworthy behind NAT/CDN). Edge DoS remains the proxy/WAF's job. See "Rate limiting policy". Caps unit-/manually verified |

## SAML IdP (SAML 2.0 Core / Bindings / Metadata / Profiles)

Handlers are `IdP` methods in `pkg/protocol/saml`; routes mounted in `pkg/server/server.go` (incl. `GET /saml/sso/init`).

| Item | Status | Notes / source |
|---|---|---|
| Implementation | ✅ | `pkg/protocol/saml` (`idp.go`/`metadata.go`/`authnreq.go`/`assertion.go`/`attributes.go`/`subjectid.go`/`sso.go`/`slo.go`/`xmlsec.go`); routes mounted |
| IdP metadata endpoint (`/saml/metadata`) — `EntityDescriptor` with ≥1 signing `KeyDescriptor` | ✅ | the `EntityDescriptor` carries an `IDPSSODescriptor` with ≥1 signing `KeyDescriptor` |
| `/saml/metadata` SSO/SLO bindings + `NameIDFormat` + `WantAuthnRequestsSigned` | ✅ unit (`metadata_test.go`) | emitted by `metadata.go` |
| SP-initiated SSO (`/saml/sso`) | ✅ | HTTP-Redirect AuthnRequest in → signed Response auto-POSTed to ACS; `ParseXMLResponse` verifies it |
| SP registry with entity ID, NameID format, attribute map | ✅ schema | `saml_sp`; `saml-sp create --kind ghes` registers + ingests metadata |
| Multi-endpoint ACS (Metadata §2.4.4) | ✅ schema | `saml_sp_acs` child table; CLI ingests all ACS from metadata |
| ACS URL validated by exact match → index lookup → is_default | ✅ | bad/unregistered ACS rejected (open-redirect guard) |
| Multiple SP signing/encryption certs per SP (rotation-friendly) | ✅ schema | `saml_sp_key (sp_id, use)` |
| `require_signed_authn_request` per SP | ✅ | unsigned AuthnRequest to a `require_signed` GHES SP → rejected |
| Both `<Response>` and `<Assertion>` signed (RSA-SHA256, exclusive C14N) | ✅ | Response sig verified SP-side; sign-both + alg unit-tested in `assertion_test.go` |
| `Destination` on `<Response>` = chosen ACS URL | ✅ | asserted by SP-side parse |
| `<SubjectConfirmationData Recipient>` = chosen ACS URL | ✅ | Profiles §4.1.4.2; asserted by SP-side parse |
| `<Audience>` = `saml_sp.entity_id` verbatim | ✅ | asserted by SP-side parse |
| `InResponseTo` echoed on Response + SubjectConfirmationData | ✅ | `ParseXMLResponse(respXML, []string{requestID}, …)` validates `InResponseTo` against the request-ID list; also `assertion_test.go` |
| Stable pairwise NameID (Core §8.3.7) | ✅ | identical NameID across 2 SSOs; 1 `saml_subject_id` row, stable `name_id` |
| Persistent 1.1-namespace NameID default (Format URI) | ✅ schema; ✅ unit (`assertion_test.go`) | `saml_sp.name_id_format` default `urn:oasis:names:tc:SAML:1.1:nameid-format:persistent`; the NameID *value* (presence + stability) is verified, the Format URI default is unit-tested |
| Attribute map as ordered JSONB array (multi + URI NameFormat) | ✅ | `attributes.go` projects the GHES map; `USERNAME` attribute verified, full map unit-tested |
| Per-SP `session_lifetime` for `SessionNotOnOrAfter` | ✅ schema; ✅ unit | set from `session_lifetime` in `assertion.go` (unit-tested) |
| Metadata freshness fields (`metadata_*`) | ✅ schema | `saml_sp.metadata_*` |
| `AuthnContextClassRef` (`PasswordProtectedTransport`) | ✅ unit | emitted in `assertion.go`, unit-tested |
| IdP metadata publishes all non-retired (live + grace) signing keys | ✅ | ≥1 KeyDescriptor; multi-key/grace-window selection unit-tested in `keys_saml_test.go` |
| Signing-key reuse: same `signing_key` signs OIDC + SAML | ✅ | the OIDC signing key is reused to sign the SAML Response |
| Issuer/EntityID = `PublicOrigins[0]` | ✅ unit | `saml.go` `entityID()`/`ssoURL()`/`sloURL()` derive from `PublicOrigins[0]` (unit-tested) |
| GHES `sp_kind='ghes'` auto-sets `require_signed_authn_request=true` | ✅ | CLI forces it for `--kind ghes`; enforcement proven |
| GHES `emails` / `public_keys` / `gpg_keys` multi-valued | ✅ schema; ✅ unit | `attribute_map.multi=true`; unit-tested in `attributes_test.go` |
| GHES `public_keys` URI NameFormat (`Name=urn:oid:1.2.840.113549.1.1.1`) | ✅ unit | emitted with URI NameFormat + OID Name; unit-tested |
| GHES `administrator` attribute literal | ✅ unit | emitted only as `"true"` when `role=='admin'`/`attributes.administrator` truthy; unit-tested |
| Single Logout (SLO) endpoint (`/saml/slo`) — IdP-local | ✅ | signed LogoutRequest → signed LogoutResponse; bound session revoked, a different session survives |
| SLO LogoutRequest signature verify + LogoutResponse sign | ✅ | redirect-binding round trip; LogoutResponse signature verified in `slo_test.go` (unit) |
| `saml_session` populated + consumed by SLO | ✅ | ≥2 `saml_session` rows; SLO revokes exactly the bound one |
| `credential_event` (factor `saml_sp`) for SSO + SLO | ✅ | `use` for SSO + `session_end` for SLO |
| **XSW defense** (signature Reference ties to the processed element's own ID) | ✅ unit | `xmlsec.go` `parseXMLSecure` + reference-tie check; XSW/duplicate-assertion negatives in `xmlsec_test.go` |
| **XXE / DTD-off parsing + duplicate-ID rejection** | ✅ unit | `xmlsec.go` `parseXMLSecure`; DTD-bearing + duplicate-ID payloads rejected (unit) |
| **SHA-1 rejected** (signature alg + digest) | ✅ unit | RSA-SHA256 only; SHA-1 sig/digest rejected on verify (unit) |
| **SP-signature cert-pinning** (verify against `saml_sp_key`, never message-embedded cert) | ✅ design; ✅ unit | verification cert-pinned to the registered `saml_sp_key`; unit-tested (sidesteps crewjam/saml#384) |
| **AuthnRequest replay single-use** (KV) | ✅ | replayed AuthnRequest ID → 2nd rejected; marker written on the issue path (so the login bounce can re-drive once) |
| **DEFLATE decompression-bomb bound (256 KiB) + document shape bound** | ✅ unit | `authnreq.go` / `slo.go` cap a decoded or inflated SAMLRequest at 256 KiB; `xmlsec.go` `checkXMLShape` refuses more than 32 levels or 5000 elements before etree builds a DOM (`xmlsec_test.go`) |
| **HTTP-Redirect query parsed once** (the signed octet string and the processed XML/RelayState come from the same params) | ✅ unit | `authnreq.go` `parseRedirectQuery`; a repeated binding param is rejected for AuthnRequest and LogoutRequest, compared by decoded name however the name is spelled (e.g. `SAML%52equest`), and a lone encoded name counts as that param, so the signature must cover it (tests in `authnreq_test.go`, `slo_test.go`). A param name, or a binding param value, that does not percent-decode is rejected too (not unit-tested) |
| **ACS open-redirect guard** (only DB-registered ACS locations) | ✅ | bad/unregistered ACS → reject; unknown SP → direct error, never a redirect |
| **AuthnRequest `ID` required (NCName)** | ✅ unit | missing/invalid request `ID` rejected (unit) |
| `IsPassive` honored → `NoPassive` Response | ✅ | `ForceAuthn`+`IsPassive` (with session; IsPassive wins) → `NoPassive` status Response, no assertion. `IsPassive` from an account that has not consented to the SP also answers `NoPassive`, since the consent page cannot be shown. The no-session+`IsPassive` path is unit-tested only (`sso_test.go`) |
| POST-binding AuthnRequest + POST-binding LogoutRequest | ✅ AuthnRequest; LogoutRequest ✅ unit | POST-binding AuthnRequest intake; POST-binding LogoutRequest parse/verify unit-tested (the REDIRECT binding is exercised for SLO) |
| No-stored-SLO-endpoint fallback → 200 `text/xml` LogoutResponse | ✅ unit | `slo.go` fallback; unit-tested only |
| No-session SSO → 302 to `Issuer+/login?return_to=<SSO URL>` | ✅ unit | the login-bounce branch is unit-tested only |
| SLO response location resolution | ✅; ✅ unit (`slo_test.go`) | the SP's `SingleLogoutService` location is parsed from the stored SP metadata at request time (`parseSPSLOEndpoint` — `ResponseLocation` else `Location`), NOT a `saml_sp_slo` child table (doesn't exist); request-supplied locations never trusted. The round-trip (302 + decodable Success `LogoutResponse` + session revoked) is verified; that the response `Location` host matches the SP's registered SLO location is unit-tested in `slo_test.go` |
| `ForceAuthn` (forced re-auth) | ✅ | triggers the re-auth bounce + single-use nonce (`pkg/authn` `DemandReauth`/`ConsumeReauth`, prefix `saml:reauth:`) — a stale session does NOT issue, a fresh login + nonce → assertion with a fresh `AuthnInstant`. `ForceAuthn`+`IsPassive` → `NoPassive`, no assertion (IsPassive wins) |
| `NameIDPolicy/@Format` honored | ✅ | a requested concrete Format we can't produce (≠ persistent, ≠ `unspecified`) → `InvalidNameIDPolicy`, no assertion; `unspecified`/absent/matching → normal assertion (`Format=emailAddress` → `InvalidNameIDPolicy`) |
| POST-binding AuthnRequest intake (`POST /saml/sso`) | ✅ | enveloped-signed AuthnRequest accepted (base64, no inflate, verified against `saml_sp_key`); POST SSO binding re-advertised in metadata |
| Signed IdP metadata + `validUntil`/`cacheDuration` | ✅ | `EntityDescriptor` signed, verifies against its own cert; `validUntil` + `cacheDuration` from `configx.SAML.MetadataValidity`; fails OPEN to unsigned if no active signing key (fail-open branch unit-tested only, `TestMetadataNoActiveKeyUnsigned`) |
| IdP-initiated SSO | ✅ | `GET /saml/sso/init?sp=<entity_id>&RelayState=<deep-link>` emits an UNSOLICITED Response (no `InResponseTo`) to the SP's DEFAULT ACS, gated by per-SP `saml_sp.allow_idp_initiated` (default false; non-opted-in → 403); `RelayState` verbatim; rate-limited per-account + per-SP; audit `reason=idp_initiated`. `saml-sp create --allow-idp-initiated` |
| Front-channel multi-SP SLO propagation | ⚠️ out of scope | SLO is IdP-LOCAL only — revokes the bound Prohibitorum session, no propagation to other SPs |
| AttributeQuery / NameIDMapping / Artifact binding | ⚠️ out of scope | optional SAML profiles |
| `default_relay_state` per SP | ⚠️ out of scope | IdP-initiated SSO passes the request's `RelayState` verbatim |
| Encrypted assertions / NameID (`saml_sp_key.use='encryption'`) | ⚠️ conditional | column exists but unused; add only on SP demand (GHES doesn't require it) |

**Accepted / deferred:**
- Front-channel multi-SP SLO — out of scope; SLO is IdP-local (revokes the bound session only).
- Assertion / NameID encryption — conditional (SP-demand); `saml_sp_key.use='encryption'` reserved but unused (GHES doesn't require it).
- No-stored-SLO-endpoint fallback returns a 200 `text/xml` LogoutResponse (unit-tested only).

**SAML residual limitations (accepted):**
- SLO↔SSO resurrection race: a concurrent SSO that already passed the session gate can mint one assertion for a session being logged out (bounded to one in-flight request, same user).

## Cryptography

| Item | Status | Notes |
|---|---|---|
| All tokens via `crypto/rand` | ✅ | 32 bytes session/enrollment/pairing secret/browser cookie, 64 bytes WebAuthn user handle |
| Bearer tokens in KV keyed by digest | ✅ | console and forward-auth sessions, sign-out passes, authorization codes, partial sessions, federation flows and confirmation grants, and pairings are stored under the SHA-256 of the token (`kv.TokenKey`); enrollment tokens stay in `enrollment.token` as issued, so the invitation list can show the link again (an admin invitation's link only within the sudo window) |
| Pairing code: rejection-sampled, unambiguous alphabet, ~40 bits | ✅ | 8 chars from 30-char alphabet |
| JWT signing: RS256 (2048-bit RSA) | ✅ design | asymmetric, widely supported |
| Unified `signing_key` for OIDC + SAML (use sig\|enc, kid rotation) | ✅ schema | `signing_key.use` |
| Key rotation: generate new, activate, retire old after grace | ✅ | `signing_key.status` + `retire_after`; see "Signing-key lifecycle states" under Operational |
| AES-256-GCM at rest with versioned DEK | ✅ design | `PROHIBITORUM_DATA_ENCRYPTION_KEY_V<n>`. DEK rotation budget (~2^32 ciphertexts per key, NIST SP 800-38D §8.3) + a re-encrypt-sweep plan |
| AAD binds ciphertext to row identity | ✅ design | AAD formats in `architecture.md` → Cryptography |
| 12-byte per-row nonce, unique per row | ✅ design | NIST SP 800-38D §5 |
| argon2id PHC for password / recovery / client_secret hashes | ✅ design | `pkg/credential/password.PHCDecode` enforces a lower-bound floor on `m`/`t`/`p` against tampered/injected stored hashes; floor is well below OWASP minimum (m≥8 MiB) — a sanity check, not a config gate |
| HSM / KMS-backed signing | ⚠️ deferred | private keys are DEK-sealed at rest (`private_pem_enc`); KMS would additionally defend a DB+env compromise |
| TLS termination | external | reverse-proxy responsibility. Every cookie that binds sign-in state to the browser (sessions, federation state / confirmation grant, WebAuthn ceremonies, handoff, OIDC test, pairing, browser) takes `Secure` + `__Host-` + `Path=/` from the public-origin scheme (`PUBLIC_ORIGIN`=https → hardened), deployment-stable, through `session.CookieNameFor`; the forward-auth cookie decides per request |
| Time skew tolerance on JWT verification | ✅ design | 30s leeway on `exp` / `iat` / `nbf` |

## Operational

| Item | Status | Notes |
|---|---|---|
| Forward-only migrations via goose | ✅ | embedded `.sql` files |
| Structured audit logs via `credential_event` | ✅ | `pkg/audit.Writer` writes `register`/`use`/`fail`/`revoke` for password/totp/recovery_code + `session:sudo_granted` + `factor_locked` (emitted by `Attempt.Failed` when a failed attempt leaves its count locked; only an unlocked count is charged, so each one is an unlocked→locked transition). Rows are best-effort: `audit.RecordOrLog` logs a structured error (factor/event/actor, no `detail`) if the DB insert fails |
| Audit-log fields: who, what, when, IP, UA, detail | ✅ | `credential_event.{account_id, factor, event, credential_ref, ip, user_agent, detail jsonb, at}`; populated by every handler that touches a credential |
| Actions taken through a PAT are traceable to the token | ✅ | `patAuthMW` marks the request context with `audit.WithPATActor`; `dbWriter.Record` adds `pat_id` to `detail` unless the call site already set one. Failed PAT authentication on the management API is recorded as `personal_access_token / fail` with `reason: pat_unknown` (no matching usable token), `reason: account_missing` / `account_disabled` (the owner no longer exists or is disabled, as at the gateway), or `reason: pat_api_not_allowed` (`selected_apps` / `all_apps` token calling the API). A database failure during the lookup is a server error and is not recorded as a failed token. These refusals are also kept by the request-diagnostic capture, with the owner's account once it is known |
| PAT access levels bound the management API | ✅ | only `full` / `sudo` tokens pass `patAuthMW`; routes tied to the browser session are `BrowserOnly` (`pat_browser_session_required`); `full` never passes a sudo check, `sudo` always does (`hasFreshSudo`); a malformed `X-Prohibitorum-PAT` header is `pat_invalid` with no cookie fallback |
| Session manager for end users (`/me/sessions`) | ✅ | |
| Admin can revoke other-user sessions | ✅ | `/accounts/revoke-sessions` |
| Live `account.disabled` check per request | ✅ | `session.LoadSession` middleware |
| Sudo mode for sensitive actions | ✅ | `handle_sudo.go`; sudo accepts 2 methods (`webauthn` / `password_totp`). `recovery_code` REJECTED (NIST §5.2 — knowledge factor MUST NOT be used for reauthentication) |
| Sudo discovery endpoint (`GET /me/sudo/methods`) | ✅ | priority `webauthn` → `password_totp` from `flow.AvailableMethods` (recovery_code excluded) |
| WebAuthn-preferred factor policy (revoke-password-totp) | ✅ | `/me/auth/revoke-password-totp` deletes password + TOTP + recovery rows transactionally; post-revoke `/auth/password/begin` → 401 |
| Rate limit on auth-sensitive endpoints (`/auth/*`) | ✅ | `pkg/authn/ratelimit` + per-account `auth_throttle`; no per-IP caps — the argon2id concurrency limit bounds `/auth/password/begin` — see "Rate limiting policy". Multi-replica caveat (in-process limiter); cross-surface coupling (login↔sudo share `auth_throttle`) |
| OpenAPI spec for management API | ✅ | huma-generated |
| Admin UI for accounts | ✅ | `/admin/users` and `/admin/users/$id` (`dashboard/src/routes/_protected.admin._admin.users*.tsx`) |
| Management HTTP API for OIDC clients / SAML SPs / upstream IdPs / signing keys / groups / app-access | ✅ | Application creation, assignment changes, providers, signing keys, groups, accounts, and instance settings require an admin. Exact application assignees may use that application's existing detail and policy operations, except that only an admin changes `requireConsent`, the redirect URIs of a client that skips consent, or a forward-auth host. `registerSudoOpHTTP` adds sudo, body-size, and content-type checks to the supplied base gate for the operations sudo protects — deleting an application or identity provider, editing an identity provider, OIDC secret rotation, the signing-key lifecycle, and verifying or promoting another account's email address; `registerAdminBodyOpHTTP` applies body controls without sudo to every other write, such as application create/edit, manager assignment, instance settings and groups. Audit events cover each mutation. Full route table in `api.md` |
| Admin dashboard UI pages for OIDC clients / SAML SPs / upstream IdPs | ✅ | `dashboard/src/routes/_protected.admin*`: `/admin/oidc-applications`, `/admin/forward-auth-apps`, `/admin/saml-applications`, `/admin/identity-providers`, `/admin/users`, `/admin/invitations`, `/admin/logs`; signing keys under `/admin/settings` |
| Consent screen | ✅ | `/oauth/authorize` sends a `require_consent` client to `/consent` unless a stored grant covers every requested scope; `prompt=consent` forces it; `prompt=none` → `consent_required` (`pkg/protocol/oidc/authorize.go`) |
| Audit-log export / SIEM | ⚠️ deferred | append-only PG `credential_event` table for now |
| Versioned DEK rotation procedure documented | ✅ | DEK compromise / rotation procedure |
| Sudo-gating posture: high-impact mutations require a recent authentication grant | ✅ | `hasFreshSudo` (`handle_sudo.go`) is the single chokepoint for sudo-gated mutations, applied via `registerSudoOpHTTP` (raw HTTP) and `registerSudoOp` (typed Huma). The gate is a pure read against the session and does not consume the grant. The route's base authorization remains separate: some application mutations accept an exact assignee, while global administration requires `admin`. Sudo covers writes to this site's credentials and keys, irreversible operations with serious impact, and writes that grant a role or hand an identity to another account; some handlers check it only for the case that does so: `PUT /accounts/{id}` when the role changes, `POST /invitations` for `role: "admin"` (and the invitation list hides admin links without it), and the admin email add and delete routes for a verified address. Reversible application-policy mutations use `registerAdminBodyOpHTTP` with exact application authorization and no sudo; global group mutations remain admin-only. `TestAdminMutationRoutesRequireSudo` serves the registered routes and asserts `sudo_required` on every configured sudo mutation without a fresh grant, and `TestTrimmedAdminRoutesAreAdminOnlyNotSudo` asserts that every other admin write does not ask for it. |
| Signing-key lifecycle states (`pending`→`active`→`decommissioning`→`retired`) | ✅ | partial unique index `one_active_signing_key (use) WHERE status='active'`; publish set = pending+active+decommissioning; activate demotes prior active→decommissioning + promotes target; background reconcile flips decommissioning→retired. Generating a new key publishes both in JWKS while the old key still signs; after activate, prior-key tokens STILL verify in grace. |
| No secret / key material in audit `detail` JSONB | ✅ | write-site invariant: every admin mutation constructs `detail` from redacted fields only (client_id, display_name, kid — never hash, secret_enc, private_pem); `assertAuditDetailNoSecret` checks every returned event |

## Rate limiting policy

The client IP can't reliably identify a client behind NAT/CDN/corporate egress — a per-IP bucket both locks out legitimate users sharing an IP and is bypassed by an attacker rotating IPs — so no rate-limit key contains an IP. The limits in place:

- **argon2id concurrency limit** — every argon2id computation (password sign-in, sudo, setting a password, recovery codes, OIDC client-secret checks, and the dummy hashes that equalize timing) takes one of `PROHIBITORUM_PASSWORD_HASH_MAX_CONCURRENT` process-wide slots (default `min(4, GOMAXPROCS)`), so hashing memory stays near slots × `memory_kib` whatever the request rate (`pkg/credential/password`). A request that waits 5 s without a slot gets `429 rate_limited` on the dashboard API and `503 temporarily_unavailable` on `/oauth/*`, both with `Retry-After: 1`. Busy is not a failed attempt: the charge it took is given back (`Attempt.NotChecked`) and no failure audit is written, and every branch that would have hashed answers it the same way, so a busy answer does not tell an existing username or confidential `client_id` from an unknown one. This replaces the per-IP caps that `/auth/password/begin` and `/auth/login/{begin,complete}` used to carry, which made every user behind a reverse proxy share one budget.
- **Account/session-keyed rate limits** — `pair_lookup:acct:`, `pair_approve:acct:` (handle_pairing.go), and `sudo:acct:` (handle_sudo.go, 2 spots). Keyed on `sess.Account.ID` or `sess.Data.SessionID`; immune to IP rotation.
- **`auth_throttle` table** — per-(account, factor, bucket) DB-backed lockout state machine for password / TOTP / recovery-code attempts. Each attempt is charged before the credential is checked, in one statement that refuses while the count is locked, so concurrent attempts cannot get past the schedule. Browsers that never signed in to the account share one bucket; a browser the account signed in on (`trusted_browser`, by the digest of its `prohibitorum_browser` cookie) has its own, so failures from elsewhere cannot lock the owner out of it. A bucket idle for `auth.throttle_quiet_period` starts over; admins lift locks with `POST /accounts/sign-in-locks/clear` (sudo); a completed reset clears them. Protects against password-spray once the attacker has a target username.

Public surfaces without account context (`/auth/password/begin`, `/auth/login/{begin,complete}`, `/auth/federation/<slug>/login`, `/auth/federation/<slug>/callback`, `/auth/enrollment/<token>/begin`, `/auth/devices/pair/begin`) rely on PKCE + state-token single-use + KV TTL for replay protection, and on `auth_throttle` once a credential failure occurs against a known account. `/auth/login/begin` stores a ceremony of a few hundred bytes in the KV for 5 minutes, and `/auth/login/complete` verifies only after popping a ceremony that `begin` issued. No DoS protection at the HTTP edge — that belongs to the deployment's reverse proxy or WAF (`config.md`, "Deployment hardening", has a per-path nginx example).

## Web (frontend)

| Item | Status | Notes |
|---|---|---|
| Passkey ceremony popup with focus trap + Esc + backdrop-click | ⚠️ deferred | |
| `AbortController` on `navigator.credentials.{create,get}` | ⚠️ deferred | |
| Body scroll lock during ceremony | ⚠️ deferred | |
| WCAG 2.1.2 No Keyboard Trap | ⚠️ deferred | |
| Concurrent ceremony preemption | ⚠️ deferred | SDK aborts prior |
| Method-selection login UX | ⚠️ deferred | WebAuthn vs password+TOTP vs federation |
| CSRF on state-changing `/me/*` | ✅ | `SameSite=Lax` session cookie + same-origin |
| Conditional UI (passkey autofill) | ✅ | `/auth/login/{begin,complete}?mediation=conditional`; the login username field uses `autocomplete="username webauthn"` |
| Content Security Policy (CSP) | ✅ | set in `pkg/webui/webui.go` (CSP + `Referrer-Policy: no-referrer` + `X-Frame-Options: DENY` + `X-Content-Type-Options: nosniff`) |
| HSTS | ⚠️ deferred | TLS-layer header; set at the reverse proxy |

## Threats this codebase does NOT protect against

- **Combined DB + environment compromise of signing keys.** Private keys are DEK-sealed at rest (`signing_key.private_pem_enc`), so a DB-only compromise doesn't yield them — but the DEK lives in the environment, so an attacker holding BOTH the database and the env (or process memory) can decrypt them. KMS/HSM-backed signing (AWS KMS / GCP KMS / Vault Transit), where the key never leaves the vault, is optional production hardening.
- **Loss of all DEK versions.** TOTP secrets and upstream-OIDC client secrets become undecryptable; users must re-enroll TOTP and re-link upstream IdPs. Operator responsibility: keep at least two consecutive `PROHIBITORUM_DATA_ENCRYPTION_KEY_V<n>` versions available during rotation.
- **Insider abuse via direct DB access.** A SQL operator can grant themselves any role/attributes, mint sessions, or extract signing keys. Standard IdP threat — mitigate with DB access controls + audit-log monitoring.
- **Sustained credential-stuffing against `/oauth/token`.** Per-`client_id` rate limiting at `/token` (and per-`account_id` / per-`sub` at `/authorize` / `/userinfo`) are per-identity, in-process buckets, not edge DoS protection; `/introspect` and `/revoke` have none. The argon2id concurrency limit keeps a flood of client authentications from exhausting memory, but while it lasts genuine RPs share the busy slots and may get `503 temporarily_unavailable`. A reverse-proxy / WAF still owns volumetric defense, and the multi-replica in-process-limiter caveat applies to the OIDC buckets and the argon2id slots too.
- **Phishing of federated upstream credentials.** Prohibitorum can only validate the assertion the upstream IdP returns; it doesn't control how the upstream authenticates. Pick upstream IdPs whose phishing-resistance matches your threat model.
- **Compromise of an SP signing cert (Pattern C).** If a SAML SP's signing cert leaks, an attacker can forge AuthnRequests from that SP — but can't forge our signed `<Response>` without our signing key, so the blast radius is "spoof the SP's identity to us," not "log in as a user."

Known limits and planned work are listed in `status.md`.

## OIDC OP notes

The OIDC OP surface (`pkg/protocol/oidc/*`) uses an RS256 alg-allowlist (rejects `alg:none`/HS256/confusion), RFC 7638 thumbprint-bound `kid` resolution, constant-time PKCE S256 verify, argon2id client-secret verify, 256-bit `crypto/rand` for all tokens/codes/jti/secrets, atomic single-use codes (`Pop`), refresh rotation + reuse→family-revoke, account-bound logout, `oidc:*` KV namespacing, and `factor=oidc_client` auditing. In addition:
- `/oauth/authorize` treats a disabled-mid-session account as signed out — the guard `sess==nil || sess.Data==nil || (sess.Account!=nil && sess.Account.Disabled)` → login bounce. (unit-tested)
- RFC 6749 §5.2 — `invalid_client` 401 carries `WWW-Authenticate` when Basic auth was used.
- Rate-limit 429s use the `temporarily_unavailable` OAuth code.
- `validateAccessToken` asserts `aud == issuer`. Every access token carries the same `aud`, so `aud` cannot tell a resource server which application a token was issued to: a token from one client passes another application's self-validating resource server unless that server checks `client_id` (`integration.md`, "Access tokens"). `/userinfo` and `/oauth/introspect` apply the same standing check (access policy, consent, revocation of the token's `sid`, enabled client), and introspection answers only the client the token was issued to.
- The `revoked_jti` denylist is pruned hourly by a background goroutine in `Serve()` (`PruneExpiredRevokedJTI`) to bound growth.
- `/oidc/logout` rejects an access token (`typ:at+jwt`) presented as an `id_token_hint`.
- The refresh grant fails closed (revokes the family) if token minting fails after a rotation, instead of locking the client out.
- An unknown or disabled client that presents a secret runs a dummy argon2id verify, so response timing does not reveal which client IDs exist (`pkg/protocol/oidc/client.go`).
- Refresh rotation is a compare-and-swap on the family record; a just-rotated token re-presented within a 10 s window returns the same successor instead of tripping reuse detection (`pkg/protocol/oidc/refresh.go`).

**Accepted / deferred:**
- Access tokens are not audience-restricted per resource (no RFC 8707 `resource` parameter); resource servers tell applications apart by `client_id`.

## Forced-re-auth and IdP-initiated SSO mechanisms

- **Forced-re-auth freshness gate.** Shared `pkg/authn` helper (`DemandReauth`/`ConsumeReauth`): on a re-auth demand it stamps a single-use KV marker `<proto>:reauth:<nonce> = <accountID>|<demand_instant>` (10m TTL, prefixes `oidc:reauth:` / `saml:reauth:`), embeds the nonce in the `/login?return_to=…&reauth=<nonce>` bounce, and on return requires the marker to still exist, the account to match, AND `session.auth_time >= demand_instant`, then consumes it via an atomic `Pop` (single-use). A stale pre-existing session's `auth_time` predates the demand — so it structurally cannot satisfy `prompt=login` / `ForceAuthn`. Binding to the account prevents a leaked nonce + any fresh session from satisfying a demand. Unit-tested in `pkg/authn/reauth_test.go` (stale session rejected; nonce single-use; expired marker re-demands; empty/never-issued nonce rejected; account mismatch rejected).
- **IdP-initiated SSO guardrails.** Per-SP opt-in via `saml_sp.allow_idp_initiated` (default false) — a non-opted-in SP → 403; delivery only to the SP's registered DEFAULT ACS (open-redirect guard, same as SP-initiated); rate-limited per-account + per-SP; `RelayState` passed verbatim as the deep-link target; audited `reason=idp_initiated`. The inherently weaker login-CSRF posture (an unsolicited Response has no `InResponseTo`, SAML Profiles §4.1.5) is the documented trade-off, mitigated by the short assertion validity window + SessionIndex + AudienceRestriction + the default-off posture (mirrors GHES).

### Session-cookie scoping

A browser holds up to `session_max_accounts` (default 10) signed-in accounts in two session cookies: `prohibitorum_session` for accounts signed in with "keep me signed in" (`Max-Age` = remember TTL) and `prohibitorum_session_temp` for the rest (no `Max-Age`). Both are scoped `Path=/`, so the browser attaches them to the root-level OIDC/SAML protocol routes (`/oauth/authorize`, `/saml/sso`, `/saml/sso/init`, `/saml/slo`). They have a deployment-stable identity — `__Host-` prefix + `Secure` in HTTPS, plain names (no `Secure`) in HTTP dev. `SameSite=Lax`, `HttpOnly`, no `Domain`. Name resolution is centralized in `pkg/session` (`SessionCookieNameFor`, `PersistentCookieName`, `TempCookieName`) and reused by the browser account set + the OpenAPI security scheme. Each account keeps its own KV session; signing one out revokes only that session. Unit tests in `pkg/session/middleware_test.go` and `pkg/session/browser_test.go` cover both deployment modes, name resolution incl. empty-origin, the value format (incl. the pre-multi-account value, read without signing anyone out), the limit across both cookies, and dropping only the entry of a disabled or deleted account.

**Limitation:** a logged-in user hitting a SAML **HTTP-POST-binding** AuthnRequest is a cross-site POST, so the `SameSite=Lax` cookie is not sent and the user bounces through `/login` once; the posted request is kept in KV and replayed afterwards (`/saml/sso?post=<key>`). `SameSite=None` is not used (broader cross-site exposure, requires always-`Secure`, increasingly browser-restricted).

**Account selection:** `prompt=select_account` is honored: it sends the browser to the account chooser, even with one account signed in, unless the request carries a valid `account_choice` ticket for the same client; with no account signed in it goes to `/login`. Without `select_account`, `/oauth/authorize` uses the account named by a verified `id_token_hint` (expiry tolerated) or uniquely matched by `login_hint`, when that account is signed in on the browser; otherwise the only account, or the chooser when there are several. The `account_choice` ticket is server-side KV (10 min), bound to the client, so an RP cannot pick the account itself; with several accounts and no choice, `prompt=none` returns `account_selection_required`. An `id_token_hint` for an account no longer signed in here never falls through to the account that is (interactive: the chooser; `prompt=none`: `login_required`), and under `prompt=none` a hint naming an account that is absent, has no access to the client or has not consented answers `login_required` alike, so a relying party cannot probe which accounts are signed in on a browser. Design and order: [api.md](api.md#which-account-a-protocol-flow-uses).

**Accepted / deferred:**
- `max_age` freshness evaluated WITHOUT clock-skew leniency (fails *stricter*, never looser; the id_token `auth_time` the RP validates is real) — no defect.
- Signed-metadata uses two unsynchronized signing-key cache reads; a key rotation landing exactly between them could (transiently, operator-controlled) advertise a cert set excluding the signer. Extremely narrow; next fetch is consistent.
- **Front-channel multi-SP SLO** and **assertion / NameID encryption** remain out of scope (`saml_sp_key.use='encryption'` reserved but unused).
