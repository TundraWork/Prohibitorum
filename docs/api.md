# Prohibitorum — HTTP API reference

Routes registered via `registerOpHTTP` / `registerSudoOpHTTP` / `registerAdminBodyOpHTTP` in `pkg/server/operations.go`. These use raw chi handlers (need `Set-Cookie` writes and direct streaming control), so OpenAPI does not cover them.

Route-to-source cross-reference:
- `pkg/server/operations.go` — `registerOpHTTP`, `registerSudoOpHTTP`, `registerAdminBodyOpHTTP`, `withFreshSudo`, `withAdminBodyControls`
- `pkg/server/server.go` — `registerOperations()` mounts every route

**Gate notation:**
- 🔓 = active admin session (`account.role = 'admin'`).
- 🔐 = the route's base gate plus a **fresh sudo grant** (valid for configured `sudo_ttl`, default 30 min; covers multiple gated actions until expiry).
- `assigned` = active session with an exact assignment for the application addressed by the route, or an admin session.

`registerSudoOpHTTP` centralises auth, JSON content type, 64 KiB body limit, and fresh-sudo enforcement. `registerAdminBodyOpHTTP` applies the same JSON/body controls without sudo; it carries every other JSON write, including reversible assigned-app policy mutations, with the `assigned` requirement instead of an admin requirement. Which actions need sudo is summarised under [Sudo grace period](#sudo-grace-period). A route-policy test asserts that each 🔐 mutation returns `sudo_required` (HTTP 401) without a fresh sudo grant.

All management and delegated routes use the `/api/prohibitorum` prefix. Administrative resource names are `oidc-applications`, `forward-auth-apps`, `saml-applications`, and `identity-providers`; CLI verbs are `oidc-client`, `forward-auth-app`, `saml-sp`, and `upstream-idp`.

---

## OIDC applications (downstream relying parties)

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/oidc-applications` | assigned | List all clients for admins, or assigned clients for other accounts. `client_secret_hash` never returned. |
| GET | `/api/prohibitorum/oidc-applications/{clientId}` | assigned | Get one assigned client. Same no-secret guarantee. |
| POST | `/api/prohibitorum/oidc-applications` | 🔓 | Create a client. Confidential clients (`public: false`): generates a 32-byte `crypto/rand` secret, returns it in `secret` **once only** — only the argon2id hash is persisted. Public clients return no secret. |
| PUT | `/api/prohibitorum/oidc-applications/{clientId}` | assigned | Full replacement of mutable config fields (display name, redirect URIs, scopes, etc). Does not touch the client secret. Scopes are the fixed set (`openid`, `profile`, `email`, `offline_access`, `groups`) plus `identity:<slug>` for an existing provider; anything else, on create or update, is `bad_request` (400). A redirect or post-logout redirect URI that is relative, carries a fragment or user information, has a `*` in its host or uses a `javascript:`/`data:`-style scheme is `invalid_redirect_uri` (400), on create or update. Only an admin may change `requireConsent`, or the redirect URIs of a client with `requireConsent: false`; an assigned account gets `403 permission_denied`. When the new redirect URIs name a host the old ones did not, the client's stored consents are deleted in the same write, so each user is asked again. |
| PUT | `/api/prohibitorum/oidc-applications/{clientId}/identity-projection` | assigned | Replace the current subject source and claim aliases without sudo. Body: `{"subjectSource":"sub|username|verified_email","claimAliases":{"output":"name|preferred_username|email|picture"}}`. Use an empty object to clear aliases. An alias adds a claim under a new name and cannot replace one that identifies the user or carries their authorization: `email`, `email_verified`, `preferred_username`, `username`, `role`, `groups`, `attributes`, `identities` and the token's own claims are rejected (`bad_request`). |
| POST | `/api/prohibitorum/oidc-applications/rotate-secret` | assigned + 🔐 | Body: `{"clientId": "..."}`. Generates and stores a new secret; returns new cleartext in `secret` **once only**. Guaranteed ≠ previous secret. |
| POST | `/api/prohibitorum/oidc-applications/delete` | assigned + 🔐 | Body: `{"clientId": "..."}`. Hard-deletes the client row. |
| POST | `/api/prohibitorum/oidc-applications/set-disabled` | assigned | Body: `{"clientId":"...","disabled":<boolean>}`. Reversibly disables or enables an OIDC application. |
| GET | `/api/prohibitorum/oidc-applications/{clientId}/managers` | 🔓 | List only safe manager-assignment views. |
| POST | `/api/prohibitorum/oidc-applications/{clientId}/managers` | 🔓 | Body: `{"accountId":<integer>}`. Assign any enabled account. Returns 204. |
| POST | `/api/prohibitorum/oidc-applications/{clientId}/managers/remove` | 🔓 | Body: `{"accountId":<integer>}`. Remove the assignment. Returns 204. |

## Forward-auth applications

Forward-auth applications are distinct from normal OIDC application administration, even though each is backed by an OIDC client. They have a fixed OIDC callback and use the same app-bound policy and manager assignment as that backing client. They have no per-app scope vocabulary: create and update bodies reject a `scopes` field with `bad_request` (400).

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/forward-auth-apps` | assigned | List all apps for admins, or assigned apps for other accounts. |
| GET | `/api/prohibitorum/forward-auth-apps/{clientId}` | assigned | Get one assigned app. |
| POST | `/api/prohibitorum/forward-auth-apps` | 🔓 | Create an app and its fixed OIDC-client configuration. |
| PUT | `/api/prohibitorum/forward-auth-apps/{clientId}` | assigned | Replace mutable forward-auth configuration (`displayName`, `host`). A forward-auth app never asks for consent, so only an admin may change `host`; an assigned account gets `403 permission_denied`. |
| PUT | `/api/prohibitorum/forward-auth-apps/{clientId}/identity-projection` | assigned | Replace the current `Remote-User` source without sudo. Body: `{"remoteUserSource":"sub|username|verified_email"}`. |
| POST | `/api/prohibitorum/forward-auth-apps/set-disabled` | assigned | Body: `{"clientId":"...","disabled":<boolean>}`. |
| POST | `/api/prohibitorum/forward-auth-apps/delete` | assigned + 🔐 | Body: `{"clientId":"..."}`. Hard-delete the app. |
| GET | `/api/prohibitorum/forward-auth-apps/{clientId}/managers` | 🔓 | List manager assignments. |
| POST | `/api/prohibitorum/forward-auth-apps/{clientId}/managers` | 🔓 | Body: `{"accountId":<integer>}`. Assign any enabled account; returns 204. |
| POST | `/api/prohibitorum/forward-auth-apps/{clientId}/managers/remove` | 🔓 | Body: `{"accountId":<integer>}`. Remove assignment; returns 204. |

---
## SAML applications (downstream service providers)

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/saml-applications` | assigned | List all registered SPs for admins, or assigned SPs for other accounts. |
| GET | `/api/prohibitorum/saml-applications/{id}` | assigned | Get one assigned SP by numeric ID. |
| POST | `/api/prohibitorum/saml-applications` | 🔓 | Register a new SP. Accepts optional raw SAML metadata XML in `metadataXml` for ACS + cert ingestion (same path as `saml-sp create --metadata-file`). |
| PUT | `/api/prohibitorum/saml-applications/{id}` | assigned | Update SP config (display name, attribute map, session lifetime, etc). When the attribute map releases an attribute (a name and its source) the old map did not, the SP's stored consents are deleted in the same write. |
| POST | `/api/prohibitorum/saml-applications/{id}/reingest-metadata` | assigned | Re-parse fresh SAML metadata XML for an existing SP (updates ACS endpoints + signing certs). When the new ACS endpoints name a host the old ones did not, the SP's stored consents are deleted in the same write. |
| POST | `/api/prohibitorum/saml-applications/delete` | assigned + 🔐 | Body: `{"id": <int>}`. Hard-deletes the SP row and child rows (`saml_sp_acs`, `saml_sp_key`). |
| POST | `/api/prohibitorum/saml-applications/set-disabled` | assigned | Body: `{"id":<integer>,"disabled":<boolean>}`. Reversibly disables or enables an SP. |
| GET | `/api/prohibitorum/saml-applications/{id}/managers` | 🔓 | List manager assignments. |
| POST | `/api/prohibitorum/saml-applications/{id}/managers` | 🔓 | Body: `{"accountId":<integer>}`. Assign any enabled account; returns 204. |
| POST | `/api/prohibitorum/saml-applications/{id}/managers/remove` | 🔓 | Body: `{"accountId":<integer>}`. Remove assignment; returns 204. |

---

## Application assignments

Only an admin can create or remove an assignment; neither needs fresh sudo. The assignment target may be any enabled account; a disabled target returns `invalid_manager_role` (400). Reads are admin-only. Every assignment list returns:

```json
[
  {
    "id": 42,
    "username": "alex",
    "displayName": "Alex Example",
    "disabled": false,
    "assignedAt": "2026-07-26T12:00:00Z"
  }
]
```

Assignments grant management authority only. They do not grant the assigned account any OIDC, forward-auth, SAML, launchpad, or PAT eligibility. Role changes preserve assignments; disablement and deletion take effect immediately through live session and account checks.

---

## App-bound access workspace

The OIDC, SAML (manual or metadata), and forward-auth creation endpoints accept optional boolean `accessRestricted`. Omitted or `false` creates an unrestricted app; `true` creates the app with no access until its policy grants access. The flag is included in the create response and committed with the app. Forward-auth creation commits its backing client, proxy configuration and access policy in one transaction.

Policy groups are reusable global definitions. Applications select any number of manual or rule groups. Manual groups hold per-account `allow` / `deny` decisions; rule groups calculate membership from current account facts. A restricted app allows an account when at least one selected manual group allows it or one selected rule group matches it, unless a selected manual group denies it. An unrestricted app remains open.

### Delegated route base and authorization

Let `BASE` be:

```text
/api/prohibitorum/managed-applications/{kind}/{appId}
```

`kind` is exactly `oidc`, `forward_auth`, or `saml`. `appId` is a percent-encoded OIDC client ID for `oidc` and `forward_auth`, or a positive decimal SP ID for `saml`. Every route requires an active session and management authority for the exact app and kind. Admins have that authority for every app; other accounts need an assignment. Unassigned, wrong-kind, nonexistent, and deleted apps deliberately return the same 404 `client_not_found` response.

All delegated mutations require JSON, are limited to 64 KiB, and do **not** require fresh sudo.

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `BASE/access` | assigned | Return the complete policy workspace. |
| POST | `BASE/access/set-restricted` | assigned | Body `{"restricted":<boolean>}`; returns the updated app summary. |
| GET | `BASE/groups` | assigned | Return the complete array of groups visible for this app and account. |
| PUT | `BASE/groups` | assigned | Replace the app's group associations atomically. Non-admin accounts may submit groups they belong to or groups already associated with the app. |
| GET | `BASE/groups/{groupId}` | assigned | Get one visible associated group. |
| GET | `BASE/groups/{groupId}/preview` | assigned | Page calculated matches; rule group only. |
| GET | `BASE/groups/{groupId}/explain/{accountId}` | assigned | Return a safe rule explanation for one active account; rule group only. |
| POST | `BASE/rule-preview` | assigned | Preview an unsaved rule document. |
| GET | `BASE/accounts` | assigned | Page active account summaries for policy selection. |

### Workspace and group association shapes

`GET BASE/access` returns:

```json
{
  "app": {
    "kind": "oidc",
    "appId": "grafana",
    "displayName": "Grafana",
    "accessRestricted": true
  },
  "accessRestricted": true,
  "providers": [{"slug": "corporate-oidc"}],
  "groups": [
    {
      "id": 8,
      "kind": "rule",
      "slug": "passkey-users",
      "displayName": "Passkey users",
      "exposedToDownstream": true,
      "rule": {
        "version": 1,
        "condition": {"fact": "login_method", "method": "passkey"}
      }
    }
  ]
}
```

`app` may additionally contain `launchUrl` and `redirectUris` for OIDC, `entityId` for SAML, or `forwardAuthHost` for forward-auth. `groups` and `providers` are arrays. A group object always has `id`, `kind`, `slug`, `displayName`, and `exposedToDownstream`; `description` is optional and `rule` exists only for `kind: "rule"`.

`PUT BASE/groups` accepts `{"groupIds":[7,8]}` and atomically replaces the selected global groups. Admins may submit any existing group. Other assigned accounts may submit groups they currently belong to or groups already selected by the app. Duplicate IDs, missing groups, and groups outside that scope are rejected without partial writes.

Rules are a version-1 closed AST. `all` / `any` use non-empty `children`; `not` has exactly one `child`; leaf facts are:

- `{"fact":"connection.provider","provider":"<known provider slug>"}`
- `{"fact":"connection.protocol","protocol":"oidc"|"steam"|"vrchat"}`
- `{"fact":"login_method","method":"passkey"|"password_totp"|"federation"}`
- `{"fact":"avatar","source":"any"|"user_uploaded"}`

Unknown fields and values are rejected. Maximums are 8 levels of nesting, 64 total nodes, and 32 children per combinator. The workspace's `providers` list is the authoring catalog; it includes known provider slugs so existing verified-connection facts remain expressible even if a provider is disabled or invite-only.

Account search and rule preview are paginated as `{"items":[...],"nextCursor":"opaque-or-empty"}` with optional `limit` and `cursor`. Preview items use `{account, matched}`; explanations use `{account, explanation}` where an explanation contains only `path`, `label`, `result`, and nested `children`, never raw identity facts. Preview and explanation evaluate every active account, administrators included, so an assigned manager who probes with chosen rules can learn which sign-in methods, providers and avatar kinds any account has. Global group definitions and manual decisions use the admin-only `/groups` routes. `GET /groups` is the exception: every signed-in account may call it, and it returns a complete array containing the admin's full directory or the non-admin caller's current memberships without rule documents.

Stable policy errors include `group_slug_conflict` (409), `group_not_found` (404), `permission_denied` (403), and `invalid_group_rule` (400). The latter supplies only `{"path":"...","reason":"..."}` in its error details. Normal API errors use the public envelope `{code, details?, requestId}`.

### Live facts, claims, and protocol enforcement

Rules evaluate current verified facts, not materialized membership: confirmed provider connections, usable passkeys, password-plus-confirmed-TOTP, qualifying federation identities, and usable avatars (any or user-uploaded). A disabled account fails before policy evaluation. Connection, credential, provider-state, or avatar changes affect the next request.

The same app policy is enforced at OIDC authorization, authorization-code exchange, refresh, and userinfo; forward-auth cookie and PAT verification; SAML SP-/IdP-initiated SSO; launchpad enumeration; and PAT app enumeration. An authorization code must be redeemed by its issuing client with the same redirect URI and PKCE verifier. A refresh token can only be used by the client that owns its family. Token exchange re-evaluates live policy; policy denial returns OAuth `invalid_grant`. Refresh denial first revokes the entire family and then returns `invalid_grant`. Userinfo re-evaluates the app identified by the access token's `client_id` and returns bearer `invalid_token` if it is now denied; introspection answers `{"active":false}` for the same token, and for a refresh token the next refresh would refuse.

Refresh, userinfo and introspection apply one set of checks to a grant each time it is used. Besides the app policy: for a client with `require_consent`, the account must still consent to every scope served, so removing an application from Connected applications ends its refresh and access tokens; an access token whose sign-in session (`sid`) was revoked — by sign-out, by ending the session, or by an account-wide sign-out — is refused; userinfo answers only for an enabled client; and a refresh family belongs to the instance of the client it was issued to, so a client deleted and created again under the same `client_id` does not inherit it. Refusals are audited with their reason (`consent_withdrawn`, `session_revoked`, `client_replaced`, or the policy reason).

When an allowed OIDC client grants `groups`, ID token and userinfo emit the sorted, deduplicated exposed slugs for that client only. A manual allow includes its exposed manual slug and every matching exposed rule slug; rule-based access includes every matching exposed rule slug. SAML emits the same app-local set only through an attribute-map `groups` source. Forward-auth emits it as `Remote-Groups`. A manual deny emits no credential or assertion, so it has no claims.

OIDC interactive denial redirects to the IdP error page carrying the flow's entry address as `return_to`, so the page can offer to run it again once an administrator grants access; `prompt=none` returns protocol-native `access_denied`. SAML interactive denial uses the IdP error page and passive denial returns `Responder` / `RequestDenied`. Forward-auth returns its normal denial response and does not issue a downstream session.

### CLI mapping

For each of `oidc-client --client-id`, `forward-auth-app --client-id`, and `saml-sp --entity-id`, use:

- `manager list|assign|remove --username <name>` for scoped manager assignments;
- `access set-restricted --restricted=true|false`;
- `group list|select|preview`;
- `decision list|set --username <name> --effect allow|deny|clear`.

---

## Identity providers (upstream OIDC, Steam, and VRChat)

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/identity-providers` | 🔓 | List providers with protocol, readiness, secret status, operator support, and searchable fields. Sealed secrets are never returned. |
| GET | `/api/prohibitorum/identity-providers/{slug}` | 🔓 | Get one provider. Same no-secret guarantee. |
| POST | `/api/prohibitorum/identity-providers` | 🔓 | Create a provider with `protocol` (`oidc`, `steam`, or `vrchat`), provider-specific `config`, optional sealed material, a mode, and the `allowSignIn` switch (default: on for every protocol except VRChat, which starts off). `auto_provision` requires sign-in on. |
| PUT | `/api/prohibitorum/identity-providers/{slug}` | 🔐 | Replace mutable display name, mode, `allowSignIn`, and provider-specific config without replacing sealed material. Omitting `allowSignIn` keeps its stored value. |
| POST | `/api/prohibitorum/identity-providers/rotate-secret` | 🔓 | Replace and seal OIDC/Steam secret material, including a secret stored for later use by a public OIDC client. |
| POST | `/api/prohibitorum/identity-providers/set-disabled` | 🔓 | Reversibly hide a provider from sign-in and block all new flows. Sessions, tokens and personal access tokens already issued through it stay valid until they expire or are revoked. |
| POST | `/api/prohibitorum/identity-providers/delete` | 🔐 | Hard-delete a provider and its linked `account_identity` rows. Sessions, tokens and personal access tokens already issued through it stay valid until they expire or are revoked, and addresses it verified stay verified. |
| POST | `/api/prohibitorum/identity-providers/{slug}/operator-session/start` | 🔓 | VRChat only. Transient Basic-auth login; returns a bounded 2FA challenge when required. Credentials are not retained. |
| POST | `/api/prohibitorum/identity-providers/{slug}/operator-session/verify` | 🔓 | VRChat only. Verify the challenge with an allowlisted 2FA method/code, seal the resulting cookie jar, and mark the provider ready. |
| POST | `/api/prohibitorum/identity-providers/{slug}/operator-session/validate` | 🔓 | VRChat only. Validate the sealed operator session without accepting credentials. The request carries no body. |

Public federation flows retain the protocol-neutral entry points. VRChat uses
the browser-bound flow API as profile proof:

| Method | Path | Notes |
|--------|------|-------|
| GET | `/api/prohibitorum/auth/federation` | List enabled, ready entry providers, each carrying `allowSignIn`. The login page filters on it; the linked-identities page still lists a sign-in-off provider. |
| GET | `/api/prohibitorum/auth/federation/{slug}/login` | Redirect externally for OIDC/Steam or to the local VRChat proof UI. A provider with sign-in off is refused with `federation_sign_in_disabled`. Optional `remember=true` query parameter carries "keep me signed in" through the flow state to the issued session. |
| GET | `/api/prohibitorum/auth/federation/{slug}/callback` | Complete external OIDC/Steam callbacks. |
| GET | `/api/prohibitorum/auth/federation/-/flows/{flow}` | Return the browser-safe local step projection. |
| POST | `/api/prohibitorum/auth/federation/-/flows/{flow}/prepare` | Submit the requested VRChat profile identity and obtain a fresh proof instruction. |
| POST | `/api/prohibitorum/auth/federation/-/flows/{flow}/verify` | Verify profile ownership. An invitation that requires a local credential returns `{"redirect":"/enroll/{token}"}` and sets no session cookie; authenticated linking returns `/security` without replacing the current session. |
| GET | `/verify/vrchat/{proof}` | Public ownership-proof explanation page; visiting it performs no account action. |
| GET | `/api/prohibitorum/enrollments/{token}` | Public-safe enrollment preview. See the shapes below. |
| POST | `/api/prohibitorum/enrollments/{token}/start-federation` | Same-origin JSON `{"provider","returnTo"}`; answers `{"redirect"}` to the provider and sets the federation-state cookie. Not routed for `GET`; a cross-site POST is refused. See `integration.md`, "Invite redemption". |
| POST | `/api/prohibitorum/enrollments/{token}/register/begin` | Begin the authoritative local WebAuthn registration or replacement ceremony. |
| POST | `/api/prohibitorum/enrollments/{token}/register/complete` | Atomically create/register or replace credentials. This is the first point that may issue a session for a proof-backed flow. |

An invitation preview carries
`{"intent":"invite","expiresAt":"<timestamp>","requireLocalCredential":<bool>,"verifiedIdentity":{"providerSlug","providerDisplayName","displayName"},"allowedMethods":[...]}`;
`verifiedIdentity` appears once the invitee has verified with the bound
provider in this browser and that provider is still usable (other browsers
see the invitation as not yet verified), and `requireLocalCredential` is
true when the invitation demands it or the bound provider has sign-in off. A
reset preview is
`{"intent":"reset","target":{"username":"<username>","displayName":"<display name>"},"expiresAt":"<timestamp>"}`,
naming the account that gets a new sign-in method. Completing a reset, with a
passkey or with a password and authenticator, removes every earlier local
sign-in method — passkeys, password, authenticator and recovery codes — and
ends the account's sessions; linked provider identities and personal access
tokens stay. A reset whose target
account cannot be read fails the preview. Both shapes also carry `atLimit`,
true when this browser already holds the maximum number of accounts and the
link's account is not one of them; completing the link would then be refused
with `409 account_limit_reached` (see
[Signing in another account](#signing-in-another-account)). No shape exposes the provider
subject, proof material, operator session, or internal enrollment snapshot.
Enrollment tokens are opaque bearer values and must not be logged or treated
as API-readable state.

`GET /api/prohibitorum/accounts` accepts debounced unified `search` plus
advanced `provider`, `field`, `value`, and `match`
(`exact`/`prefix`/`contains`) query parameters. Provider descriptors constrain
valid fields/operators, and filtering occurs before cursor pagination.

Admin account responses (list, detail, and updates) include `oidcSubject`, the
canonical UUID sent as `sub` in OIDC ID tokens and UserInfo. PostgreSQL generates
it once with `gen_random_uuid()` when the account is created. It is distinct
from numeric `id`, is read-only, and stays unchanged when profile fields change.
The admin account details page displays it with a copy button.

---

## Signing keys

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/signing-keys` | 🔓 | List all signing keys. Returns `kid`, `status`, `use`, `algorithm`, `publicJwk`, and the `activatedAt`, `decommissionedAt`, `retireAfter` timestamps, newest first by creation. The x509 certificate and creation time are not in the response. Sealed private key **never** returned. |
| POST | `/api/prohibitorum/signing-keys/generate` | 🔐 | Mint a new RSA-2048 signing key (RFC 7638 thumbprint `kid`, JWK, self-signed x509). Enters `status=pending`; immediately published in JWKS + SAML metadata. Prior active key continues signing until `activate` is called. |
| POST | `/api/prohibitorum/signing-keys/{kid}/activate` | 🔐 | Promote a `pending` key to `active`. In one transaction: prior `active` → `decommissioning` (sets `retire_after = now() + grace`), target → `active`. New tokens signed by new key; old key stays in JWKS during grace window. Returns 404 `credential_not_found` if kid not found or not in `pending` state. |
| POST | `/api/prohibitorum/signing-keys/{kid}/retire` | 🔐 | Move a `pending` or `decommissioning` key to `decommissioning` with `retire_after = now() + grace` (`decommissioned_at` is set only the first time). Calling it on a key that is already `decommissioning` therefore postpones its retirement rather than hastening it. Returns 409 `active_key_no_replacement` if called on the `active` key (refuses to remove the only signer), 404 `credential_not_found` for a `retired` or unknown kid. Background reconcile loop promotes `decommissioning` → `retired` once `retire_after` has passed. |

### Signing-key lifecycle states

```
pending ──activate──► active ──activate(new)──► decommissioning ──reconcile──► retired
```

- **pending** — generated, published in JWKS + SAML metadata, NOT signing.
- **active** — the single current signer (partial unique index `one_active_signing_key (use) WHERE status = 'active'`; exactly one per `use` at any time).
- **decommissioning** — retired from signing but still published in JWKS + SAML metadata for verifying tokens signed before cutover. Background loop flips to `retired` once `retire_after < now`.
- **retired** — no longer published; private key is dead weight in DB.

The publish set for `/oauth/jwks` and `/saml/metadata` is `status IN ('pending', 'active', 'decommissioning')`. Signing always uses the single `active` key.

**Key-cache caveat.** The OP signing-key cache is per-process. `Provider.InvalidateKeyCache()` is called by every admin key mutation so the replica processing the mutation picks up the change immediately; in a multi-replica deployment other replicas pick up within the 5-minute cache TTL. The background reconcile loop (decommissioning→retired) does NOT call `InvalidateKeyCache` — harmless lag in the safe direction (a non-signing key lingers in JWKS slightly longer than its `retire_after`).

---

## Sign-in page

The sign-in page's look is one **appearance** document, returned whole by `/config` and the admin GET and replaced whole by the PUT. Every field is always present, whichever background source is selected, so switching source keeps the other sources' settings. It is decoded strictly: an unknown field, a missing field or an out-of-range value is `400 bad_request`.

```jsonc
{
  "background": {
    "source": "none" | "color" | "gradient" | "bing" | "unsplash" | "pixabay" | "images",
    "color": "#1f6f8b",                              // lowercase #rrggbb
    "gradient": "dawn" | "lagoon" | "aurora" | "dusk" | "mist" | "ember",
    "bing": { "market": "zh-CN", "showCaption": true }, // de-DE en-AU en-CA en-GB en-IN en-US es-ES fr-CA fr-FR it-IT ja-JP pt-BR zh-CN
    "unsplash": { "query": "", "order": "random" | "carousel", "intervalSeconds": 10 }, // query: 0–64 characters, no surrounding whitespace or control characters; interval 5–3600
    "pixabay": { "query": "", "lang": "zh", "order": "random" | "carousel", "intervalSeconds": 10 }, // query as Unsplash's; lang: one of Pixabay's search languages (cs da de en es fr id it hu nl no pl pt ro sk fi sv tr vi th bg ru el ja ko zh); the keyword is matched in that language
    "images": { "order": "random" | "carousel", "intervalSeconds": 10 } // 5–3600
  },
  "card":     { "translucent": false, "opacity": 80, "blur": true },    // opacity 0–100 (%)
  "capsules": { "translucent": true,  "opacity": 70, "blur": true },
  "cardPosition": "left" | "center" | "right",     // default "center"; applies from 1024px wide, narrower windows centre the card
  "theme": "switchable" | "light" | "dark"          // default "switchable"; light or dark fixes the public pages' theme and hides their theme switch; the console is unaffected
}
```

An instance that never saved one gets the default above (`source: "none"`, `cardPosition: "center"`, `theme: "switchable"`). Values are case-sensitive; `"Left"`, `"system"` or `null` are `400 bad_request` like any other value outside its set. Bing and Unsplash pictures are loaded by the browser from `https://www.bing.com` and `https://images.unsplash.com`; the server only fetches their metadata (cached for an hour; a failed refresh keeps serving the previous answer). Pixabay's terms forbid permanent hotlinking and its picture addresses expire after a day, so the server downloads each picture itself and serves it from this site; the browser never contacts Pixabay for a picture, and no CSP change is needed. `order` and `intervalSeconds` mean the same for Unsplash and Pixabay as for uploaded images: one picture at random per visit, or a carousel changing every `intervalSeconds`; the interval is kept while `order` is `random`.

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/config` | public | The boot payload also carries `loginAppearance` (the document above), `loginImages: [{id, url, etag}]` in upload order, listed whichever source is selected, and the maintenance notice: `maintenanceMode`, `maintenanceMessages` (one text per UI language, `{}` when none) and `maintenanceDefaultLocale` (the fallback language). |
| GET | `/branding/login-images/{id}` | public | An uploaded image, byte-for-byte as uploaded, with `ETag`/304 and `Cache-Control: public, max-age=300`; the type is sniffed. 404 for an unknown or non-positive id. A matching `If-None-Match` is answered without reading the image. |
| GET | `/branding/wallpaper` | public | The pictures for the saved source as `{source, pictures: [...]}`, `Cache-Control: no-store`, reachable during maintenance. Bing sends today's picture alone, `{imageUrl, title, copyright, copyrightUrl}` (the last three left out while `showCaption` is off). Unsplash sends the whole cached batch (up to 30) in Unsplash's order, each `{imageUrl, photographer, photographerUrl, photoUrl}` with links tagged `utm_source=prohibitorum&utm_medium=referral`; the browser picks one at random or rotates through them. Pixabay sends the whole cached batch (up to 20, kept for 24 hours as its terms ask) in Pixabay's order, each `{imageUrl, photographer, photoUrl}`: the credit shows only the author, linked to the photo page, and `imageUrl` is this site's `/branding/wallpaper/images/pixabay/{id}`. 404 `wallpaper_not_configured` for any other source; 503 `wallpaper_unavailable` when the upstream fails with nothing cached or rejects (or lacks) the key. |
| GET | `/branding/wallpaper/images/{source}/{id}` | public | One picture of the source's current cached batch, downloaded by the server and served as this site's own bytes: the content type is sniffed (jpeg/png/webp) and `X-Content-Type-Options: nosniff` is set, `ETag` is the content's sha256 with `Cache-Control: public, max-age=86400` and 304 on a matching `If-None-Match`. The id's shape is each source's (Pixabay: 1–20 digits). 404 for an unknown source, a malformed id or one not in the batch; 503 `wallpaper_unavailable` when the download fails. Reachable during maintenance. |
| GET | `/api/prohibitorum/admin/settings/login-appearance` | 🔓 | `{appearance, hasUnsplashKey, hasPixabayKey}`. Neither key is ever returned. |
| PUT | `/api/prohibitorum/admin/settings/login-appearance` | 🔓 | `{appearance, unsplashAccessKey?, pixabayApiKey?}` → 204. A key left out keeps the saved one; a new one (1–128 of `[A-Za-z0-9_-]`) is checked with its service, then sealed with the current data encryption key; both keys may be given at once. 400 `unsplash_key_required` / `pixabay_key_required` when the source is that service and no key is given or saved; 400 `unsplash_key_invalid` / `pixabay_key_invalid` when the service rejects the key; 502 `unsplash_unreachable` / `pixabay_unreachable` when it cannot be asked. Audit reason `login_appearance_updated`. |
| DELETE | `/api/prohibitorum/admin/settings/login-appearance/unsplash-key` | 🔓 | → 204, also when no key was saved. 409 `unsplash_key_in_use` while the saved source is `unsplash`. Audit reason `unsplash_key_removed`. |
| DELETE | `/api/prohibitorum/admin/settings/login-appearance/pixabay-key` | 🔓 | → 204, also when no key was saved. 409 `pixabay_key_in_use` while the saved source is `pixabay`. Audit reason `pixabay_key_removed`. |
| GET | `/api/prohibitorum/admin/settings/login-appearance/wallpaper` | 🔓 | The settings preview's pictures for draft parameters, in the same `{source, pictures}` shape: `?source=bing&market=…` (always with the caption), `?source=unsplash&query=…` or `?source=pixabay&query=…&lang=…` (with the saved key). 400 `bad_request` for a value the appearance would refuse; 400 `unsplash_key_required` / `pixabay_key_required` with no saved key; 503 `wallpaper_unavailable` when the upstream fails. |
| POST | `/api/prohibitorum/admin/settings/login-images` | 🔓 | Raw PNG, JPEG or WebP bytes, ≤ 5 MiB, each side 1–10000 px and at most 25 megapixels in total; stored and served unmodified. 201 `{id, url, etag}`. 400 `avatar_too_large` / `avatar_invalid_image`; 409 `login_images_full` at 10 images. Audit reason `login_image_added` with `imageId`. |
| DELETE | `/api/prohibitorum/admin/settings/login-images/{id}` | 🔓 | → 204. 404 `login_image_not_found`. Removing the last image is allowed while the source is `images`; the page then shows its own background. Audit reason `login_image_removed` with `imageId`. |
| PUT | `/api/prohibitorum/admin/settings/maintenance` | 🔓 | Body `{"maintenanceMode": <bool>, "maintenanceMessages": {"en": "…", "zh": "…"}, "maintenanceDefaultLocale": "en"|"zh"}` → 204. One notice per UI language, each ≤500 characters; empty texts mean "no notice in that language" and are dropped; `maintenanceMessages` may be omitted or `{}` (clears the notices). 400 `bad_request` for a malformed body, an unknown language key, an unknown or missing `maintenanceDefaultLocale`, or an over-long notice; 400 `maintenance_default_notice_required` when any language has a notice but the default language does not. Audit reason `maintenance_enabled` / `maintenance_disabled` with `defaultLocale`. While maintenance is on, non-admin accounts are refused on the protocol back channel too: `/oauth/token` (authorization-code and refresh grants), `/oauth/userinfo` and `/oauth/introspect` answer `503 temporarily_unavailable` for a non-admin account's code or token, audited with reason `maintenance`. The refusal revokes nothing, so the same refresh token works again once maintenance ends. Access and ID tokens already issued stay valid until they expire wherever they are verified locally against the JWKS. `/oauth/revoke` keeps working. |

## Audit events

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/audit-events` | 🔓 | Query `credential_event` rows. Filterable by `factor`, `event`, `accountId`, `since`, `until`. Keyset pagination via `cursor` + `limit`. Each event carries `accountUsername` from a join on `account`, omitted for events without an account or whose account has been deleted. `detail` JSONB passed through verbatim — no secret material (write-site invariant). |

Policy and assignment events are written to `credential_event` for admins and assigned accounts:

- manager assignment/removal uses `factor: "app_manager"` and events `app_manager_assigned` / `app_manager_removed`;
- restriction changes, group create/update/delete, and manual allow/deny/clear use `factor: "app_policy"` with `access_restricted_set`, `register`, `update`, `revoke`, `access_granted`, `access_denied`, or `access_revoked` as applicable;
- live protocol denial uses `factor: "oidc_client"` or `factor: "saml_sp"` and `event: "access_denied"`.

Policy records identify the actor, app kind/ID, group ID, action, and target account when applicable. They omit rule JSON, evaluated facts, identity metadata, credentials, secrets, hashes, and private keys.

---

## Account credentials (admin view)

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/accounts/{id}/credentials` | 🔓 | List WebAuthn credentials for any account. Returns `id`, `credentialIdSuffix` (last 4 characters only), `nickname`, `lastUsedAt`, `cloneWarningAt`, `createdAt`. |
| POST | `/api/prohibitorum/accounts/credentials/delete` | 🔓 | Body: `{"accountId": <int>, "credentialId": <int>}`. Admin force-revokes a passkey. |

### Sign-in locks (admin)

Repeated failed password, authenticator-code or recovery-code attempts lock that method for a while (`PROHIBITORUM_AUTH_THROTTLE_SCHEDULE`). Browsers the account never signed in on share one count; a browser it signed in on keeps its own, so others' failures do not lock the owner out of it.

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/accounts/{id}/sign-in-locks` | 🔓 | `{"items":[{factor, lockedUntil, failedAttempts, knownBrowser}]}`, latest lock first. `factor` is `password`, `totp` or `recovery_code`; `knownBrowser` is `true` for the count of one browser the account signed in on, `false` for the shared count. |
| POST | `/api/prohibitorum/accounts/sign-in-locks/clear` | 🔓 + sudo | Body: `{"id": <int>}`. Drops every lock and failure count of the account. 204. Audit `update` with `action: clear_sign_in_locks`. |

---

## Application launchpad (self-service)

`GET /api/prohibitorum/me/apps` returns the signed-in account's authorized, enabled,
launchable apps. Entries contain `kind`, `id`, `name`, `launchUrl`, and optional
`iconUrl` / `accentColor`. OIDC entries also contain `requireConsent` (including
explicit `false`); other protocols omit it.

An OIDC app with `requireConsent: false` appears on the home page without a saved
consent grant and has no revoke action there, including when an older grant still
exists. Apps requiring consent show a revoke action once a consent grant exists. This
display policy does not bypass the server's app access controls.

`POST /api/prohibitorum/me/apps/saml-launch?sp=<entity id>` opens an IdP-initiated
SAML app as the account the request acts as (`X-Prohibitorum-Account`). It binds an
account choice to that account and returns `{"redirect": "/saml/sso/init?sp=…&account_choice=<nonce>"}`;
the launcher navigates there, so the app opens as the tab's account rather than the
browser's default one. 403 `app_access_denied` when the SP is unknown, disabled, or
does not admit the account. Browser session only.

## Avatars (self-service)

An account can store an uploaded avatar (source `user`) and one avatar per connected upstream (source `upstream:<slug>`). One of them, or `none`, is in effect.

In this section 🔓 means an active session of any user; the routes act on the caller's own account.

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/me/avatar` | 🔓 | `{activeSource, sources}`. `activeSource` is `user`, `upstream:<slug>` or `none`; an account that never had an avatar reports `none`. `sources` lists the stored avatars, the upload first and then the upstreams by source key, each as `{source, label?, url}`: `label` is the upstream's display name and is omitted for the upload, `url` is the preview address. An upstream that has not supplied a picture is not listed. Empty account: `sources: []`. |
| PUT | `/api/prohibitorum/me/avatar` | 🔓 | Raw image bytes, ≤ 5 MiB, at most 10000 px on a side and 25 megapixels in total, re-encoded to WebP and stored as `user`. The upload takes effect only if the user has never picked an avatar; otherwise the current choice stays. 204. 400 `avatar_too_large` / `avatar_invalid_image`. Audit reason `avatar_upload` with `activated`. |
| PUT | `/api/prohibitorum/me/avatar/selection` | 🔓 | Body `{"source": "user" \| "none" \| "upstream:<slug>"}`. Makes that source the active avatar and records that the user has picked one. 204. 400 `avatar_source_unavailable` when the source has no stored image. |
| DELETE | `/api/prohibitorum/me/avatar` | 🔓 | Deletes the upload. If it was in effect, the first stored upstream avatar takes its place, or `none` when there is none. This does not count as a pick. 204. |
| GET | `/avatar/{subject}` | public | Serves the active avatar with an `ETag`; 404 when there is none or the account is disabled. `?source=` serves a stored source only to a browser signed in to that account; any other caller gets 404, as for a source that does not exist. |

Upstream avatars are fetched while a sign-in, a connection or an invitation registration through that upstream completes, so the picture is stored by the time the browser is redirected. If the upstream hands out the same picture URL as last time, nothing is downloaded. A failed or timed-out fetch (10 seconds) is logged and does not stop the sign-in; the stored avatar stays and the next sign-in tries again. If the upstream gives no picture URL, the stored avatar is kept. An OIDC provider whose config carries `authenticateAvatarFetch: true` sends the sign-in's access token as `Authorization: Bearer …` on that picture fetch, to whatever avatar URL the provider returned — the setting is the operator's explicit instruction to send the token. Go's client drops the header if a redirect changes host; a provider without the setting (or without an access token, as the implicit flow) fetches anonymously.

Until the user picks an avatar through the selection endpoint (including `none`), an upload or an upstream avatar may take effect on its own: an upload always does, and an upstream avatar does when no avatar is in effect. After the first pick, only the user changes the active avatar. In both cases a new picture from the upstream that is already in effect replaces the one shown.

## Account emails (self-service)

An account can hold several email addresses; at most one — always verified — is the primary that downstream applications receive. In this section 🔓 means an active session of any user; none of the routes require sudo.

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/me/emails` | 🔓 | `{emails, deliveryAvailable, limit}`. Emails sorted primary first then by creation. Each: `{id, address, verified, verifiedVia?, verifiedProvider?, primary, createdAt, verifiedAt?}`. `deliveryAvailable` is false when SMTP is not configured; `limit` is the per-account cap (10). |
| POST | `/api/prohibitorum/me/emails` | 🔓 | Body `{"address"}`. Adds an unverified address. 201. 422 `email_invalid`; 409 `email_limit_reached` / `email_exists`. |
| POST | `/api/prohibitorum/me/emails/{id}/send-code` | 🔓 | Body `{"locale?": "zh"\|"en"}`. Mails a 6-digit code (15-minute TTL, 5 attempts). 202 `{resendAfterSeconds, expiresInSeconds}`. 409 `email_delivery_unavailable` (no SMTP) / `email_already_verified`; 429 `rate_limited` with `Retry-After` (60s per-address cooldown, 10/hour per account, 5/hour per address across accounts; no IP keys); 502 `email_delivery_failed` (code invalidated). |
| POST | `/api/prohibitorum/me/emails/{id}/verify` | 🔓 | Body `{"code"}`. 200 with the address (becomes primary when the account has none). 422 `email_code_invalid` (+`attemptsRemaining`); 410 `email_code_expired`; 409 `email_unavailable` (deliberately detail-free). |
| POST | `/api/prohibitorum/me/emails/{id}/primary` | 🔓 | Makes a verified address the primary. 200 with the refreshed list. 409 `email_not_verified_for_primary`. |
| DELETE | `/api/prohibitorum/me/emails/{id}` | 🔓 | 204; the primary cannot be deleted (409 `email_primary_undeletable`). |

An id that belongs to another account answers 404. Every mutation writes an audit row (`factor=email`); codes are never audited or logged.

## Account emails (admin)

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/accounts/{id}/emails` | admin | `{emails, limit}`; same ordering; `verifiedBy` carries the asserting admin's username for `verifiedVia=admin`. |
| POST | `/api/prohibitorum/accounts/{id}/emails` | admin (+ sudo when `verified`) | Body `{"address", "verified?", "primary?"}`. `primary` without `verified` is 422. 201. 409 `email_taken` when another account already verified the address. |
| POST | `/api/prohibitorum/accounts/{id}/emails/{emailId}/verify` | admin + sudo | Admin assertion (`verified_via=admin`, operator recorded). 200. 409 `email_taken`. |
| POST | `/api/prohibitorum/accounts/{id}/emails/{emailId}/primary` | admin + sudo | 200 with the refreshed list. 409 `email_not_verified_for_primary`. |
| DELETE | `/api/prohibitorum/accounts/{id}/emails/{emailId}` | admin (+ sudo when verified) | 204. May remove the primary: the earliest-verified remaining address is promoted, or the account keeps no primary. |
| GET | `/api/prohibitorum/admin/settings/mail` | admin | `{configured, host?, port?, security?, from?}` — credentials never returned. |
| POST | `/api/prohibitorum/admin/settings/mail/test` | admin | Body `{"to", "locale?"}`. Sends a test mail; 5 per admin per minute. 202. 422 `email_invalid`; 409 `email_delivery_unavailable`; 502 `email_delivery_failed`; 429 `rate_limited`. |

A verified address is an identity applications can match on, so the admin routes that assert, promote or remove one need a fresh sudo grant (`401 sudo_required` otherwise); adding or removing an unverified address does not. `PUT /accounts/{id}` does not accept an `email` field; addresses are managed through the routes above, and `AccountView` carries `primaryEmail?`.

## Personal access tokens (self-service)

Self-service PAT management routes. These are **not** admin-gated — any enrolled user may call them on their own account.

Gate notation for this section:
- 🔓 = active user session (no admin role required)
- 🔐 = active user session + **fresh sudo grant** (same TTL as the admin sudo grant; prevents dormant-session minting)

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/me/tokens` | 🔓 | List the calling user's PATs. Each row (`PersonalAccessTokenView`): `id`, `name`, `tokenHint` (non-secret display aid = token prefix + last 4 chars, e.g. `prohibitorum_pat_…a1b2`), `access` (`selected_apps`, `all_apps`, `full` or `sudo`), `apps` (`[{clientId, displayName}]`, always present; non-empty only for `selected_apps`, ordered by display name), `createdAt`, `expiresAt` (omitted when no expiry), `lastUsedAt` (omitted until first use). The raw token secret is **never returned** here. |
| POST | `/api/prohibitorum/me/tokens` | 🔐 | Create a new PAT. Body: `{name, expiresInDays?, access, appClientIds?}`. `name` is required (1–128 chars). `expiresInDays` is an **integer number of days** (not a timestamp): omitted or `0` = no expiry; valid range 1–3650; a negative value or one above 3650 is rejected (`bad_request`). `access` is required and one of `selected_apps`, `all_apps`, `full`, `sudo`; any other value, and any unknown body field, fail schema validation (`validation_failed`, 422). `selected_apps` needs a non-empty `appClientIds` with no duplicates, every entry an app `GET /me/token-apps` would currently return (`oidc` or `forward_auth`); the other three levels must not carry `appClientIds` at all (an empty array counts) — violations are `bad_request`. The token row and its app list are written in one transaction. Generates a cryptographically random token; the response is `{token, pat}` where `token` is the plaintext, revealed **once only** — only the hash is persisted. Creating any PAT needs a fresh sudo grant, which a `sudo` PAT satisfies, so a `sudo` PAT can mint further PATs. |
| POST | `/api/prohibitorum/me/tokens/revoke` | 🔐 | Body: `{"id": <int>}`. Revokes the specified PAT. The caller must own the token; revoking another user's token returns 404. A `full` PAT gets `401 sudo_required`; a `sudo` PAT or a browser session inside its sudo window may revoke. |
| GET | `/api/prohibitorum/me/token-apps` | 🔓 | List the OIDC and forward-auth apps the calling user can currently list on a PAT, ordered by `displayName` then `clientId`. Each entry: `clientId`, `displayName`, `kind` (`oidc` or `forward_auth`). SAML apps, disabled apps and apps the access policy denies are omitted. The live app-bound policy, not manager assignment, determines this list. |

### PAT access levels

A PAT carries exactly one `access` level; each includes the ones before it. A PAT can also sign in to the owner's OIDC applications at `/oauth/authorize` under the same app rules as the gateway (see [`integration.md`](integration.md#signing-in-with-a-pat-automation-clients)). No level widens what the owner may do: the gateway and the OIDC sign-in still apply the app access policy, and the management API still applies the owner's role and app-manager assignments.

| `access` | Forward-auth gateway and OIDC sign-in | Management API | Sudo checks |
|----------|----------------------|----------------|-------------|
| `selected_apps` | only the apps listed on the token (others → 403) | `403 pat_api_not_allowed` | — |
| `all_apps` | every app the owner can use | `403 pat_api_not_allowed` | — |
| `full` | every app the owner can use | as the owner, including every admin write outside the sudo list | fail with `401 sudo_required` |
| `sudo` | every app the owner can use | as the owner | always pass |

### Calling the management API with a PAT

Send the raw token in `X-Prohibitorum-PAT: prohibitorum_pat_<43 chars>` (no `Bearer` prefix; `Authorization` is not used for PATs). The header selects PAT authentication for every `/api/prohibitorum/` route except `/api/prohibitorum/forward-auth/*`, which applies the gateway rules to the same header. Once the header is present — even empty — the request is judged as a PAT request only and never falls back to a cookie. A value that is empty, repeated, lacks the `prohibitorum_pat_` prefix, or contains whitespace or a comma inside it returns `401 pat_invalid` (spaces around the value are removed by the HTTP server before the check); so does an unknown, expired or revoked token, or one whose owner no longer exists. A disabled owner returns `403 account_disabled`; disabling an account also revokes all of its tokens, so none works again when it is enabled. If the token or its owner cannot be looked up because the database is unavailable, the response is `500 server_error`, not `pat_invalid`. `last_used_at` is updated only when the route serves the request (a response below 400), and audit events caused by the token carry `pat_id` in `detail`.

| Code | Status | When |
|------|--------|------|
| `pat_invalid` | 401 | Malformed header; unknown, expired or revoked token; missing owner. |
| `pat_api_not_allowed` | 403 | A `selected_apps` or `all_apps` token calls the management API. |
| `pat_browser_session_required` | 403 | Any PAT calls a browser-only route (below). |

Public routes and the SAML protocol endpoints never see the PAT principal. Among the OIDC endpoints only `/oauth/authorize` accepts the header, as described in [`integration.md`](integration.md#signing-in-with-a-pat-automation-clients). The maintenance gate treats a non-admin PAT owner like a signed-in non-admin. In the OpenAPI document PAT-capable operations list both the `prohibitorumSession` and `prohibitorumPAT` security schemes; browser-only ones list only the session.

**Browser-only routes** (they depend on the browser session or issue browser credentials): `/me/sudo/methods`, `/me/sudo/begin`, `/me/sudo/complete`; `/me/credentials/register/begin|complete`; `/consent` and `/saml-consent` (GET and POST); `/me/identities/link/{slug}/begin` (POST, body `{"returnTo"}`, answers `{"redirect"}`) and `/me/identities/link/{slug}/callback`; `/require-identity/{ticket}`; `/identity-providers/{slug}/tests`, `/tests/{id}`, `/tests/{id}/complete`; `/identity-providers/{slug}/operator-session/start|verify|validate`; `/me/devices/pair/lookup|approve|cancel`; `/me/apps/saml-launch`. Under a PAT, `GET /me/sessions` reports `isCurrent: false` for every session.

### Cross-origin write requests

Every non-safe-method request to the site is checked by the global
cross-origin protection middleware: requests whose `Sec-Fetch-Site` (or, for
older browsers, `Origin`) marks them as coming from another site are refused
with `403 {"code":"cross_origin_request"}` before any session or body
processing. Requests without either header — CLI, PAT, and server-to-server
callers — are unaffected, and each configured `public_origin` is accepted as
a trusted origin. The machine endpoints that intentionally accept cross-site
POSTs (`/oauth/token`, `/oauth/revoke`, `/oauth/introspect`,
`/oauth/userinfo`, `/saml/sso`, `/saml/slo`) are exempt.

---

## Personal access tokens (admin oversight)

Admin routes for inspecting and revoking any user's PATs. Gate notation follows the global conventions at the top of this file.

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/accounts/{id}/tokens` | 🔓 | List all PATs belonging to account `{id}`. Returns the same `PersonalAccessTokenView` shape as `GET /me/tokens` (`id`, `name`, `tokenHint`, `access`, `apps`, `createdAt`, `expiresAt?`, `lastUsedAt?`). Raw token secret is **never returned**. |
| POST | `/api/prohibitorum/accounts/tokens/revoke` | 🔓 | Body: `{"id": <int>}`. Admin force-revoke of any PAT by its numeric ID. Returns 404 if the token does not exist. |

---

## Browser sessions and accounts

One browser can be signed in to several accounts at once, up to `PROHIBITORUM_SESSION_MAX_ACCOUNTS` (default 10, see [config.md](config.md#core)). Each account has its own session; signing one account in or out leaves the others as they are.

### Session cookies

| Cookie (`__Host-` prefix and `Secure` in HTTPS deployments) | Holds | Lifetime |
|---|---|---|
| `prohibitorum_session` | accounts signed in with "keep me signed in" | `Max-Age` = `session_remember_ttl` |
| `prohibitorum_session_temp` | accounts signed in without it | no `Max-Age`; the browser drops it when its session ends |

Both are `HttpOnly`, `SameSite=Lax`, `Path=/`, with no `Domain`. A cookie has only one lifetime, hence two. The value is a list of entries:

```
value  = "2:" entry *( "~" entry )
entry  = seq "." account_id "." token
seq    = 1*base36             ; millisecond time the account first signed in on this browser
token  = 43 base64url characters
legacy = account_id "." token  ; the single-account value of earlier releases, read from prohibitorum_session only
```

Sorting the entries of both cookies by `seq` gives the browser's fixed account order; the first account in it is the **default account**. Signing an account in again (a new sign-in, a re-authentication, a reset) replaces its entry but keeps its `seq`, so neither the order nor the default account moves; a different "keep me signed in" choice moves the entry to the other cookie. A new account goes to the end. The limit counts the entries of both cookies together. An entry that does not parse is dropped and the others are kept. An entry whose session expired or was revoked, or whose account was deleted or disabled, is dropped on the next request that reads it, and the cookies are rewritten; a disabled account that the request selected still answers `account_disabled`. A legacy value is read as one entry and rewritten in the new format the next time the cookies are written, so upgrading signs nobody out. A cookie left with no entries is cleared.

Two more cookies come with sign-in:

| Cookie (`__Host-` prefix and `Secure` in HTTPS deployments) | Holds | Lifetime |
|---|---|---|
| `prohibitorum_browser` | a random value naming this browser to the sign-in throttle; the server keeps its SHA-256 for each account that signed in here | `Max-Age` 400 days, refreshed at each sign-in |
| `prohibitorum_pairing` | the secret of a device pairing this browser started; `/auth/devices/pair/status` and `/complete` find the pairing by it | the pairing's 5 minutes; cleared when the pairing is redeemed |

`prohibitorum_browser` is `SameSite=Lax`, `prohibitorum_pairing` `SameSite=Strict`; both `HttpOnly`, `Path=/`, no `Domain`. Neither signs anything in on its own. A browser holds one pairing at a time: starting a second pairing page replaces the cookie, and the first page can no longer complete.

### Choosing the account a request acts as

| Header | Direction | Meaning |
|---|---|---|
| `X-Prohibitorum-Account: <account ID>` | request | Act as this account. Read only under `/api/prohibitorum/`; protocol endpoints ignore it. A value that is not a positive decimal integer returns `400 bad_request`; an account not signed in on this browser returns `401 account_not_signed_in`. |
| `X-Prohibitorum-Account: <account ID>` | response | The account whose session the request used. Set whenever the session came from the cookies; never set for PAT requests. |

Without the request header a request acts as the default account. The dashboard sends the header only while more than one account is signed in. It treats a response header naming another account, or `account_not_signed_in`, as its tab's account having signed out.

Account IDs are not secret (`/me` returns them and the cookies carry them), but console URLs carry a short reference `u` instead, so addresses and browser history do not show them. `u` is the first 4 hex digits of an HMAC-SHA256 of the account ID, keyed with `instance_settings.account_ref_key` (32 random bytes generated on first start, independent of the data encryption key, so rotating that key does not change `u`). When two accounts on the same browser share those 4 digits, both use 8. The server computes `u` and puts it into account lists and the console addresses it redirects to; it never reads `u` from a URL. The dashboard matches `u` against the account list by prefix.

### Routes

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/auth/accounts` | public | `{limit, accounts:[{accountId, u, username, displayName, avatarUrl?}]}` in the fixed order, valid entries only; `accounts: []` when none. Ignores `X-Prohibitorum-Account`. `u` already has 4 or 8 digits as this browser's accounts require. |
| POST | `/api/prohibitorum/auth/logout` | public | Signs out only the account the request acts as (the header's, else the default account): its entry is removed and its session revoked; the other accounts stay signed in. 204, also when that account is not signed in here. Audit `session_end`, reason `logout`. |
| POST | `/api/prohibitorum/auth/logout-all` | public | Signs out every account on this browser and clears both cookies. 204. One `session_end` per account, reason `logout_all`. |

### Signing in another account

Every route that issues a session adds an account to the browser instead of replacing the cookie: `POST /auth/login/complete` (passkey), `/auth/totp/verify` (password + TOTP), `/auth/recovery-code/verify`, `/auth/devices/pair/complete`, `/enrollments/{token}/register/complete` and the enrollment password + TOTP completion, the upstream sign-in callback, `POST /auth/federation/-/confirm` and the VRChat flow. All of them work while the browser is already signed in.

- The limit is checked before a session is issued. When the browser is at the limit, an account not yet on it is refused with `409 account_limit_reached` and no session is issued; signing in again as an account already there always works. Enrollment checks before it consumes the invitation, so a refused registration can be retried. The upstream callback is a page navigation, so at the limit it redirects to `/error?reason=account_limit_reached`. The first-sign-in confirmation checks before it creates the account.
- The JSON completions answer `{"redirect": "<path>", "account": {"accountId": 12, "u": "3fa9"}}`. `redirect` is the validated `return_to`. When it is a console page (not under `/oauth/`, `/oidc/`, `/saml/`, `/api/` or `/.well-known/`) and the browser now holds more than one account, it carries `u=<the new account's u>`, so the page opens as that account. Enrollment continues to `/`, with `u` under the same rule. Server redirects to console pages during a sign-in or a protocol flow (`/consent`, `/saml-consent`, `/require-identity/{ticket}`, `/setup-signin`, `/error?reason=app_access_denied`) follow the same rule.
- The enrollment preview (`GET /enrollments/{token}`) carries `atLimit: true` when the browser is at the limit and the account the link is for is not already signed in on it.

### Linking an identity

`POST /api/prohibitorum/me/identities/link/{slug}/begin` (🔐, sent with `X-Prohibitorum-Account`) takes `{"returnTo": "/security"}`, sets the federation state cookie and answers `{"redirect": "<upstream URL>"}`; the page then navigates there. It replaces the earlier `GET`, which a page navigation could not send with the header. The callback and the VRChat link flow use the session recorded when the link began, not the default account, so the identity is linked to the account whose tab began it.

### Error codes

| Code | Status | When |
|------|--------|------|
| `account_not_signed_in` | 401 | `X-Prohibitorum-Account`, or the account picked on the chooser, names an account not signed in on this browser. |
| `account_limit_reached` | 409 | Signing in another account while this browser holds the maximum number of accounts. |
| `account_chooser_expired` | 404 | The account-chooser ticket does not exist or has expired. |

`/oauth/authorize` with `prompt=none` returns the OIDC error `account_selection_required` to the client's `redirect_uri` when several accounts are signed in and the request does not say which one to use (see [Which account a protocol flow uses](#which-account-a-protocol-flow-uses)).

---

## Account chooser

When a protocol flow cannot tell which of the browser's accounts to use, it sends the browser to the chooser page `/choose-account?ticket=<nonce>`. The choice is kept in a KV ticket `account-chooser:<nonce>` (32 random bytes, base64url; 10 minutes) that holds the flow kind (`oidc`, `saml`, `saml_init` or `require_identity`), the application, the URL to resume, an optional `login_hint` and, once picked, the account. The protocol endpoint is then reopened with `account_choice=<nonce>`. A relying party cannot forge the choice, a ticket made for one application is ignored by another, and the ticket can be used again until it expires, so a choice survives re-authentication and the consent page on the way back to the same request.

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/account-chooser?ticket=<nonce>` | public | `{app:{kind, key, name, iconUrl?}, accounts:[{accountId, u, username, displayName, avatarUrl?, allowed}], loginHint?, otherAccountUrl}`. `app.key` is `oidc:<client_id>` or `saml:<sp id>`. `allowed` is the live app-access decision for that account, without the reason. `otherAccountUrl` is the sign-in page for "Use another account", with `login_hint`. 404 `account_chooser_expired`. |
| POST | `/api/prohibitorum/account-chooser` | public | `{ticket, accountId}` → `{"redirect": "<resume URL>&account_choice=<nonce>"}`. 404 `account_chooser_expired`; 401 `account_not_signed_in` when the account is not on this browser; 403 `app_access_denied` when it may not use the application. The account can be changed by posting again. |
| GET | `/api/prohibitorum/account-chooser/continue?ticket=<nonce>` | public | Page navigation. "Use another account" signs in with this as `return_to`, and the sign-in records the account it signed in on the ticket, whichever method it used. 302 to the resume URL with `account_choice` when the ticket has an account that is still signed in here, else 302 `/choose-account?ticket=<nonce>`; a missing ticket redirects to `/error?reason=account_chooser_expired`. |
| POST | `/api/prohibitorum/account-chooser/switch` | signed in | "Use another account" on the consent pages. `{"kind":"oidc","consentTicket":"…","returnTo":"/oauth/authorize?…"}` or `{"kind":"saml","consentTicket":"…"}`. The consent ticket is read, not consumed, and must belong to the account the request acts as; an OIDC `returnTo` must be a same-origin `/oauth/authorize` URL for the consent ticket's client. Answers `{"redirect": "/choose-account?ticket=<nonce>"}`. An invalid consent ticket returns the consent page's own error. The current account stays signed in. |
| POST | `/api/prohibitorum/me/apps/saml-launch?sp=<entity id>` | signed in | The launcher's entry to an IdP-initiated SAML app. Creates a ticket already bound to the account the request acts as and answers `{"redirect": "/saml/sso/init?sp=…&account_choice=<nonce>"}`, so the app opens as the tab's account. 403 `app_access_denied` when that account may not use the SP. |

### Which account a protocol flow uses

`/oauth/authorize` decides after the client and parameter checks and before the access policy, in this order:

1. A valid `account_choice` (the ticket exists, its kind and client match, it has an account, and that account is signed in here) → that account. It also satisfies `prompt=select_account`.
2. Skipped with `prompt=select_account`: an `id_token_hint` that verifies (an expired one is accepted) and names a session or account signed in here → that account; otherwise a `login_hint` that matches exactly one signed-in account by username or verified email, ignoring case → that account.
3. `prompt=select_account` → the chooser, or the sign-in page when no account is signed in.
4. No account signed in → the sign-in page, with `login_hint` passed on to fill in the username; `prompt=none` answers `error=login_required`.
5. One account → that account, as before — unless an `id_token_hint` was sent and names an account not signed in here: then the chooser (pre-filled with that account), and `prompt=none` answers `error=login_required`. The request never continues silently as an account the client did not ask for.
6. Several accounts → the chooser; `prompt=none` answers `error=account_selection_required`.

With `prompt=none`, a hint (`id_token_hint` or `login_hint`) gets an answer only for an account the client could be given anyway. A hint naming an account that is not signed in here, or one that is signed in but may not use the client or has not consented to it, answers `error=login_required` — the same as an account that is not signed in — instead of `account_selection_required`, `access_denied` or `consent_required`, so a client cannot learn which other accounts are signed in on the browser.

The access policy, `max_age` / `prompt=login`, consent and the authorization code then apply to the chosen account's session, so the ID token's `sid` is that session. A re-authentication bounce carries `login_hint=<the account's username>`; signing in again as an account already on the browser is never refused by the limit and keeps its place. Discovery lists `select_account` in `prompt_values_supported`.

`/saml/sso` and `/saml/sso/init`: with more than one account and no valid `account_choice`, the browser goes to the chooser and resumes at the same address the sign-in would return to (the original URL for the Redirect binding, `/saml/sso?post=<key>` for the POST binding); `account_choice` is appended after the signed query string, as `reauth` is. `IsPassive` with several accounts and no choice answers `NoPassive`, and so does `IsPassive` from an account that has not consented to the SP, since the consent page cannot be shown. `ForceAuthn` re-authenticates the chosen account, with its username filled in. `/saml/sso/resume?ticket=` uses the account bound to the consent ticket; with an `account_choice` for a different account it consumes the old consent ticket, checks access for the chosen account, and then either asks that account for consent or issues its assertion.

`GET /api/prohibitorum/require-identity` uses the same order (ticket kind `require_identity`). Forward auth signs in to its domain through `/oauth/authorize`, so the same choice applies there.

Page navigations carry no header, so the maintenance gate lets one through when any account on the browser is an admin, and a protocol endpoint checks maintenance again for the account it chose. An API request is judged by the account it acts as.

---

## Require identity

GET /api/prohibitorum/require-identity is a browser navigation an application
sends the user to when it needs an identity from one of its listed providers.
Parameters: `client_id` (an enabled OIDC client), `redirect_uri` (exactly one of
its registered redirect URIs), `providers` (repeatable provider slugs, 1–10 after
duplicates collapse, each an enabled provider) and an optional `id_token_hint`
(an ID token this instance issued for that client; it may be expired). It never
returns JSON. In order:

| Case | Response |
|---|---|
| Unknown or disabled client | 302 `/error?error=require_identity_invalid_client` |
| `redirect_uri` missing or not registered | 302 `/error?error=require_identity_invalid_redirect_uri` |
| No providers, more than 10, or one unknown or disabled | 302 `/error?error=require_identity_invalid_providers` |
| `id_token_hint` unverifiable or for another client | 302 `/error?error=require_identity_invalid_id_token` |
| No account signed in on the browser | 302 `/login?return_to=<this request>` |
| `id_token_hint` names an account signed in on the browser | that account is used for the rows below |
| `id_token_hint` names an account not signed in on the browser | 302 `/require-identity/{ticket}`, a ticket marked as a mismatch; its "Use another account" opens the sign-in page with that account filled in and signs nobody out |
| Several accounts, no `id_token_hint`, no valid `account_choice` | 302 `/choose-account?ticket=<nonce>` (see [Account chooser](#account-chooser)) |
| No access to the application | 302 `/error?reason=app_access_denied&return_to=<this request>` (the link carries no application name; the page shows its general title and offers to run `return_to` again), audited `access_denied` |
| A confirmed link at any listed provider | 302 to `redirect_uri` as registered, with no parameters |
| Otherwise | 302 `/require-identity/{ticket}` |

A ticket lives 30 minutes and only the session that created it can read it. With
more than one account on the browser the redirect to `/require-identity/{ticket}`
carries that account's `u`.

GET /api/prohibitorum/require-identity/{ticket} (browser session) returns the
in-between page's data: `{client:{displayName,iconUrl?}, redirectUri, entryUrl,
mismatch, satisfied, providers:[{slug,displayName,iconUrl?}]}`. `providers` keeps
the request's order and leaves out providers turned off since; `satisfied` is
false for a mismatch. A ticket that is gone, expired, held by another session, or
whose application was turned off returns 410 `require_identity_ticket_expired`.

A link begun with `return_to=/require-identity/{ticket}` returns to that page
when it completes (both the OIDC/Steam callback and the VRChat verify). Any other
`return_to` returns to `/security`.

## Sign-in login context

GET /api/prohibitorum/forward-auth/login-context?return_to=<encoded URL>
is public, read-only and no-store. It names the application the sign-in page
is headed to, for every protocol's login bounce:
{"application":{"label":"App","host":"app.example.test",
"iconUrl":"/icon/oidc_client/svc?v=abcd1234"}} when the same-origin return_to matches a registered, enabled application,
{"application":null} when it does not. host and iconUrl are omitted when not
derivable: host is the host of the request's redirect_uri (ordinary OIDC), the
registered forward-auth host, or the host of the SP's ACS URL the assertion
would be posted to (SAML); iconUrl is the application's uploaded icon, built
like every other icon URL, and is absent when it has none. It never
authorizes a request, never consumes state, and never renews a gateway state's
five-minute lifetime.

- Forward auth: the /oauth/authorize URL must match a registered, enabled
  forward-auth client, its exact callback URI, and a live gateway state with
  the same client, original host and S256 verifier. The label is the
  registered display name, or the registered host when the name is empty.
- Ordinary OIDC: the /oauth/authorize URL's client must be registered and
  enabled with the exact redirect_uri among its registered list. The label is
  the client's display name, or the host of the request's own redirect_uri
  when the name is empty — a registered host the caller already sent, so the
  fallback discloses no other registered address.
- SAML: the return_to may be /saml/sso (the AuthnRequest is re-parsed,
  signature included, without consuming its single-use ID; a POST-binding
  request waiting on the sign-in is read from its kept form through
  `?post=<key>`) or /saml/sso/init
  (sp must name a registered, enabled SP opted into IdP-initiated SSO). The
  label is the SP's display name, or its entity_id when the name is empty.

Missing/repeated return_to, malformed query encoding, an origin other than the
issuer's, a path other than /oauth/authorize, /saml/sso or /saml/sso/init,
userinfo/fragments, duplicate security parameters, missing
client_id/redirect_uri/response_type (OIDC URLs), or a query over 16 KiB
returns 400 bad_request. Storage failures return 503 database_unavailable or
kv_unavailable. Errors contain no input URL or credential. Login remains
available when this optional explanation cannot load.

A sign-in through an upstream provider names the same application on the
pages after the upstream. The federation login resolves its return_to by the
rules above once, when the flow begins, and keeps a reference to the
registration (a gateway state lives five minutes, an upstream sign-in may take
longer). `GET /api/prohibitorum/auth/federation/-/flows/{flow}` and
`GET /api/prohibitorum/auth/federation/-/confirm` then carry
`"application":{"label","host","iconUrl"}`, read from the registration's
current name and icon and omitted when the flow names none or the application
has since been disabled or removed. The confirm view also carries `returnTo`,
the validated path the sign-in continues to, so declining hands the sign-in
page its application back. A failed upstream callback redirects to `/error`
with the flow's `return_to`, which the page resolves through this endpoint.

## Forward-auth verify endpoint

| Method | Path | Gate | Notes |
|--------|------|------|-------|
| GET | `/api/prohibitorum/forward-auth/verify` | — | Traefik ForwardAuth target. See below for response semantics. |

**Browser (cookie) flow** — no `X-Prohibitorum-PAT` header present:
- `200` + `Remote-*` identity headers: valid forward-auth cookie + live access check passed. A cookie is valid only while the Prohibitorum session it came from is not revoked, and only for the application instance and host it was issued for.
- `302` to login: no valid cookie — browser is redirected into the Prohibitorum OIDC login flow. The response also sets a host-only login-binding cookie (`__Host-prohibitorum_forward_auth_login` in HTTPS deployments); the callback completes only in the browser that holds it.
- `503`: the session behind the cookie could not be checked, or maintenance mode blocks the account.
- `400`: a request bound for login carries an `X-Forwarded-Uri` that is not empty and does not start with `/`, usually a proxy misconfiguration.
- `403`: `X-Forwarded-Host` is not a registered forward-auth service.

**PAT (API) flow** — `X-Prohibitorum-PAT: <token>` header present (raw token, no Bearer prefix). Terminal: never redirects.
- `200` + `Remote-*` identity headers: valid PAT, owner is active and authorized.
- `401`: token is invalid, expired, or revoked; or the owning account is disabled.
- `403`: valid token, but the owner is not authorized for this application by the live app-bound policy or the PAT's app restriction.

The PAT path takes precedence: if an `X-Prohibitorum-PAT` header is present the request is always handled as a PAT regardless of any cookie. Empty, repeated or malformed PAT headers, including whitespace or a comma inside the value, return 401; spaces around the value are removed by the HTTP server before the check. A database failure during the lookup returns 503. A `selected_apps` PAT reaches only its listed apps (403 elsewhere); the other levels reach any app the owner may use. `Authorization` is ignored by this verifier and remains available to the protected application. Proxies must strip `X-Prohibitorum-PAT` after verification and preserve `Authorization`.

### Forward-auth sign-out

`GET /api/prohibitorum/forward-auth/sso-logout?rd=<app URL>[&token=<pass>][&done=1]` is the page navigation an app's `/.prohibitorum-forward-auth/sign_out` link ends on. `rd` is used only when it is a registered forward-auth host; otherwise the browser goes to `/`.

| Case | Response |
|---|---|
| `done=1` | 302 to `rd`. Nothing is revoked and no pass is checked: the confirmation page's "Back to the app" uses it. |
| No account signed in on the browser | 302 to `rd` |
| A valid single-use pass whose account is signed in here | Only that account is signed out (audit `session_end`, reason `forward_auth_signout`); the browser's other accounts stay signed in. 302 to `rd`. |
| Otherwise (no pass, a used or expired one, or its account is not here) | 302 `/sign-out?rd=<app URL>`, the confirmation page |

With one account the confirmation page asks to sign it out. With several it lists them, each with its own sign-out button (`POST /auth/logout` sent with that account's `X-Prohibitorum-Account`); once the last one is signed out the page returns to sso-logout, which then finds no account and goes back to the app. The page never redirects to `rd` itself. See [forward-auth.md](forward-auth.md#sign-out).


## Sudo grace period

A successful full sign-in or sudo verification permits repeated sensitive actions
for `PROHIBITORUM_AUTH_SUDO_TTL` (default `30m`). Reading the status does not extend that window.

`GET /api/prohibitorum/me/sudo/methods` requires a session and returns
`{methods: [...], fresh: boolean}` with `Cache-Control: no-store`. Clients can use
`fresh` to avoid requesting another step-up while a grant is still valid.
Every protected endpoint continues to check the grant server-side; the status
response is not a credential and is not cached as one.

### Signing out other sessions

Each change on the first list below — a passkey removed, the password or
authenticator set, replaced or removed, recovery codes replaced, an identity
unlinked — ends every other session of the account once it is saved, and
signing in with a recovery code ends every earlier one. `POST
/me/sessions/revoke-others` does the same on request, without sudo, and
answers `{"revoked": <count>}`; called with a personal access token, which
has no session of its own, it ends every session of the account. What a session signed in to ends with it: its
forward-auth sessions, access tokens and refresh tokens. Personal access
tokens are not affected.

### Which actions need sudo

Sudo protects writes to this site's credentials and keys, irreversible
operations with serious impact, and writes that grant a role or hand an
identity to another account. Everything else is checked only for the
caller's session and role. Without a grant these return
`401 {"code":"sudo_required"}` and change nothing:

- Security page: adding (`/me/credentials/register/begin`) or removing
  (`/me/credentials/delete`) a passkey; setting, replacing or removing the
  password and authenticator (`/me/password/set`, `/me/totp/verify`,
  `/me/password-totp/verify`, `/me/auth/revoke-password-totp`); replacing
  recovery codes (`/me/recovery-codes/regenerate`); linking or unlinking a
  federated identity; creating or revoking a PAT (`/me/tokens`,
  `/me/tokens/revoke`).
- Approving a new device (`/me/devices/pair/approve`). The new device's
  session claims the approving session's `amr` and upstream identity
  provider, not a hardware key it never used.
- Deleting an OIDC, forward-auth or SAML application; rotating an OIDC client
  secret; editing or deleting an identity provider (its configuration decides
  which upstream accounts sign in as the local accounts linked to it).
- Generating, activating or retiring a signing key.
- Lifting an account's sign-in locks (`/accounts/sign-in-locks/clear`).
- Deleting an account, reissuing its registration link, and changing its role:
  `PUT /accounts/{id}` asks for sudo only when `role` differs from the
  account's current role, so a profile edit with the same role needs none.
  Creating an invitation with `role: "admin"` grants the same role and asks
  too; outside the sudo window `GET /invitations` omits the `token` and `url`
  of admin invitations.
- Asserting, promoting or removing another account's verified email address:
  verifying an address and making it primary, adding one with `verified`, and
  deleting a verified one.

Renaming a passkey, ending your own sessions and revoking consent stay ordinary.
Disabling an account, revoking another account's passkeys, PATs or sessions,
user invitations, unverified email addresses, instance settings, groups,
application create/edit and managers, icons, identity-provider creation,
secrets and enablement, the VRChat operator session, and the
request-diagnostic lookup need no sudo, so a `full` PAT can call them within
the owner's role.

### Upstream OIDC endpoint configuration

OIDC provider config requires the issuer, client, scopes, claim and network settings, plus:

| Field | Values and behavior |
|---|---|
| configurationMode | discovery reads issuer metadata; manual never requests discovery. |
| endpoints | Object with authorization, token, userinfo and jwks, each an absolute URL or null. In discovery mode null uses metadata and a URL overrides it. Manual requires authorization/token/jwks; null userinfo skips that request. Empty strings are rejected. |
| tokenAuthMethod | discovery, client_secret_basic, client_secret_post or none. discovery is only valid with discovery mode; it selects basic before post, defaults to basic when metadata omits supported methods, and rejects unsupported-only metadata. |
| pkceMethod | S256 or off. Public clients (none) require S256. Off omits the challenge, method and verifier; nonce and state remain, and the nonce of the ID token from the token endpoint is then what binds the code to the sign-in: off is rejected with a JWKS endpoint of `none` or without `openid` in scopes, and a token response without an `id_token` fails instead of falling back to UserInfo. |
| responseType | Optional: code (the default, also when the field is absent), id_token or `id_token token`. code runs the authorization-code flow. id_token sends `response_type=id_token` with a nonce and no PKCE, and signs in from the verified ID token alone: no token request, no access token and no UserInfo. `id_token token` sends that response type, so the fragment also carries an access token: the ID token must carry an `at_hash` and the pair must match (a missing or mismatched hash is refused), the token reaches the server in the relayed callback query string (see [`integration.md`](./integration.md#sign-in-response-id-token-only-implicit-flow)) and is then kept in callback memory only, and it is used for one UserInfo request when the ID token has no picture (plus the authenticated avatar fetch). The identity itself still comes from the verified ID token. Both implicit values require `openid` in scopes and are rejected with a JWKS endpoint of `none`. The upstream client must allow that response type. |

Claim names (username/displayName/email/picture/subject) are matched against the claim keys as spelled first; when no claim carries that exact name, the name is evaluated as a [gjson](https://github.com/tidwall/gjson) path, so nested values are addressable (`avatar.large`, `emails.0.email`). For the profile fields a path ending on a number or boolean yields its text; one ending on an object, array or null reads as absent. The subject claim only accepts a string or an exact integer — booleans and floats are rejected.

Public clients can be created without a secret. A stored secret is retained when switching to none, but is neither decrypted nor sent. Rotation can store a secret before switching back to a confidential method. An enabled confidential provider requires a configured secret. Secret material is never returned by reads. Invalid, unknown or duplicate config fields are rejected with bad_request.

Authentication does not retry with another method after a token endpoint failure. Providers with inaccurate metadata must explicitly select basic or post. Login flows retain their resolved endpoint snapshot; changing provider configuration or rotating the secret rejects older flows before exchanging their codes.

### Administrator OIDC diagnostics

These OIDC-only endpoints require an administrator session, except for the browser callback. Starting, completing and reading a test by id also require the session and browser that started it; `/tests/latest` does not, because it holds no values, so any administrator reads it from any browser. Responses use no-store. POSTs require an empty body; cross-origin writes are refused by the global protection described above.

| Method | Path | Behavior |
|---|---|---|
| GET | /api/prohibitorum/identity-providers/{slug}/effective-config | Resolve saved configuration afresh and return mode, fetchedAt, callbackUrl and fields. Each field contains value and source (discovery, override or manual). Manual mode makes no discovery request. Limited to 20 reads per administrator per minute. |
| POST | /api/prohibitorum/identity-providers/{slug}/tests | Return id, authorizationUrl and expiresAt. Limited to six starts per administrator per minute. Register the separate test callback with the upstream provider first. |
| GET | /api/prohibitorum/auth/federation/{slug}/test/callback | Accept one code, one id_token (an implicit responseType, relayed from the fragment via the relay page served only for such providers), or an OAuth error with error_description and a test state and matching browser cookie; redirect to the fixed provider management page with only an opaque test ID. Normal login/link state is rejected. |
| POST | /api/prohibitorum/identity-providers/{slug}/tests/{id}/complete | Exchange the saved code and validate the ID token, or verify the saved id_token for an implicit responseType, then fetch configured UserInfo for the code flow, through the same OIDC adapter login uses. Concurrent/repeated calls return the running or completed result without another exchange. |
| GET | /api/prohibitorum/identity-providers/{slug}/tests/latest | Return `{"latest": null}` or the outcome of the provider's most recent finished test: status (succeeded or failed), finishedAt, stale (the provider configuration changed since) and, for each mapped identity field, its source, claim and whether the provider returned it. Never carries claim values or documents. Kept 30 days, one per provider, overwritten by each finished test. |
| GET | /api/prohibitorum/identity-providers/{slug}/tests/{id} | Read the retained result using the same administrator session and browser. |

Tests expire ten minutes after creation and bind the account, session, browser, provider, saved configuration and resolved endpoint snapshot. Configuration or secret changes reject a pending exchange. A test calls the same OIDC adapter as login for authorization, the callback iss check, code exchange or the id_token verification for an implicit responseType, ID token validation, the UserInfo fallback and claim mapping; it stops before admission checks. No business account, identity, invitation or local session is created or updated. The test browser cookie is separate from the normal federation cookie. For a provider with an implicit responseType the authorization request uses its `response_type`; the response arrives in the redirect fragment, so the callback first serves the fragment relay page, and the token exchange stage reports `skipped`. The `id_token token` response's access token is retained in the test record until completion — bounded by the record's ten-minute TTL, deleted the moment the test completes or fails, never present in the result, the API response or logs — so the test runs the same at_hash check as login (a missing or mismatched hash fails the id_token stage with `access_token_hash`) and one UserInfo request; the plain `id_token` response carries no token anywhere, so its userinfo stage stays skipped with `implicit_no_token_retained`.

Results contain status (awaiting_callback, ready, running, succeeded or failed), expiresAt, stages and optional identity, idToken and userinfo. Stages cover discovery, authorization, callback, token exchange, ID token validation and UserInfo, with safe endpoint origin/path, available duration/status, a standard error code and request ID. A failed callback stage also carries the provider's front-channel error_description verbatim (size-bounded, dropped when over 8 KiB); back-channel upstream bodies, such as a token endpoint's error text, are never included. idToken is the verified ID token payload and userinfo the UserInfo response, each as compacted JSON text in `json` that keeps the provider's numbers and key order; a document over 64 KiB compacted carries only `omittedBytes`. identity holds issuer, subject, username, displayName, email, emailVerified and picture as login maps them, each with value, source (id_token, userinfo or configuration) and the claim read. When the provider returns no ID token, the ID token stage is skipped and UserInfo becomes required: its absence fails with userinfo_required, a missing subject claim with subject_missing, and identity comes from UserInfo with the issuer from configuration. In the code flow, when an ID token is present, UserInfo is still requested once for display and a different sub fails with userinfo_subject_mismatch. With the plain `id_token` response no UserInfo request is made, its userinfo stage stays skipped and the result carries no userinfo document; the `id_token token` response runs one UserInfo request from its retained access token. Results never include the raw ID token, access or refresh tokens, raw token responses, authorization codes, client secrets or PKCE verifiers. Discovery failures return 503 upstream_temporarily_unavailable with a safe discovery stage and details; the page retains prior effective values marked stale.

The callback page completes a ready test once; subsequent refreshes only read the result. A running exchange can be polled for at most 30 seconds by the page, with a manual read afterward. If a worker stops during an exchange, its result can remain running until expiry; the code is never replayed. Create a new test after expiry.
