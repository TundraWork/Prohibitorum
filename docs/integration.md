# Integrating with Prohibitorum

How a relying party (RP) — backend service, SPA, or legacy SaaS — authenticates its users against Prohibitorum.

Interactive sign-in and consent run in the dashboard: an OIDC authorization or a
SAML request that needs the user signs them in at `/login` and asks for consent at
`/consent` or `/saml-consent`.

## Pick a pattern

| Pattern | When | Trust assumption |
|---|---|---|
| **A. OIDC Authorization Code + PKCE** | Any RP with a back-end; mobile apps with a server; CLI tools using a loopback redirect | Standard. Strongest. Start here. |
| **B. SAML 2.0 SP** | Legacy SaaS / on-prem apps that only speak SAML (GitHub Enterprise Server, older Atlassian, etc.) | Use when SAML is the only option. |

**Start with A** — the largest library ecosystem, and you stop worrying about session theft, cookie domains, and revocation propagation.

Apps behind a Traefik reverse proxy can instead be gated at the proxy with ForwardAuth — see [`forward-auth.md`](forward-auth.md).

---

## Pattern A — OIDC Authorization Code + PKCE

The full OP surface is mounted at the **issuer root**, NOT under `/api/prohibitorum`: `/oauth/authorize`, `/oauth/token`, `/oauth/userinfo`, `/oauth/introspect`, `/oauth/revoke`, `/oidc/logout`, `/oauth/jwks`, `/.well-known/openid-configuration`. Copy-pasteable curl examples in "OIDC OP" below.

### One-time setup

Register a client with `prohibitorum oidc-client create` (it generates + argon2id-hashes the secret, printing it once — see "OIDC OP"). Raw SQL remains possible for advanced cases:

```sql
INSERT INTO oidc_client
  (client_id, client_secret_hash, display_name, redirect_uris,
   post_logout_redirect_uris, allowed_scopes,
   require_pkce, allowed_code_challenge_methods,
   client_auth_method, id_token_signed_response_alg,
   subject_type, application_type)
VALUES (
  'gateway-prod',
  -- public client: NULL secret_hash; require_pkce MUST be true (a DB CHECK
  -- rejects require_pkce=false for client_auth_method='none')
  NULL,
  'Gateway (prod)',
  ARRAY['https://gateway.example.com/auth/callback'],
  ARRAY['https://gateway.example.com/'],
  ARRAY['openid', 'profile'],
  true,
  ARRAY['S256'],
  'none',
  'RS256',
  'public',
  'web'
);
```

A confidential client may set `require_pkce = false` to allow authorization
without a `code_challenge` — do this only for apps that cannot send PKCE;
they then hold the client secret as their only credential. Public clients
always require PKCE.

For confidential (back-end-only) clients: generate a strong random secret, hash with argon2id (PHC format) into `client_secret_hash`, and set `client_auth_method` to `'client_secret'`. Such a client may present its secret either in the HTTP Basic header or in the request body — both channels are accepted. `client_auth_method` takes only `'client_secret'` or `'none'`; it records whether the client is confidential or public, not which channel it must use.

Prefer the CLI over raw SQL: `oidc-client create` takes `--require-pkce`
(default true; `--require-pkce=false` relaxes a confidential client, refused
together with `--public`) and `oidc-client update` takes the same flag (its
default `true` re-enables PKCE on every update, so pass `--require-pkce=false`
each time to keep a client relaxed).

### The flow

```
RP ────────────────────────────────────────► Prohibitorum
 │                                              │
 │ 1. Browser-initiated:                        │
 │    302 → /authorize?                         │
 │        client_id=...                         │
 │       &response_type=code                    │
 │       &scope=openid profile                  │
 │       &redirect_uri=https://...              │
 │       &state=<random,csrf>                   │
 │       &code_challenge=<base64url(sha256)>    │
 │       &code_challenge_method=S256            │
 │       &nonce=<random>                        │
 │                                              │
 │   ◄────────────────── (login if needed; user picks a method)
 │                                              │
 │ 2. 302 → redirect_uri?code=...&state=...&iss=https://auth.example.com
 │                                              │
 │ 3. Back-end POST /token                      │
 │      grant_type=authorization_code           │
 │      code=...                                │
 │      redirect_uri=https://... (verbatim)     │
 │      code_verifier=<random>                  │
 │      client_id=gateway-prod                  │
 │      [client_secret if confidential]         │
 │                                              │
 │   ◄── { id_token, access_token, refresh_token, token_type: "Bearer" }
 │                                              │
 │ 4. Validate id_token:                        │
 │      - Fetch JWKS (cache by kid).            │
 │      - Verify signature with alg=RS256.      │
 │      - Verify iss = configured issuer.       │
 │      - Verify aud = client_id.               │
 │      - Verify exp > now.                     │
 │      - Verify nonce = the value sent in (1). │
 │                                              │
 │ 5. Establish your own RP session from the    │
 │    id_token's claims.                        │
```

### Claims in the ID token

```json
{
  "iss": "https://auth.example.com",
  "sub": "8a1f4e2c-6b7d-4c39-9e0a-2f5d1b7c3e91",
  "aud": "gateway-prod",
  "exp": 1769950000,
  "iat": 1769949400,
  "auth_time": 1769949390,
  "amr": ["hwk"],
  "nonce": "<echoed back from /authorize>",
  "username": "alice",
  "displayName": "Alice Smith",
  "role": "admin",
  "attributes": {
    "department": "platform",
    "can_admin_models": true
  }
}
```

- `sub` is the **stable** account id unless the application's subject source is `username` or `verified_email`. Key your local user table on it. Deleting an account frees its username for a later account, and an address released by one account can later be verified by another, so with either of those subject sources the application can treat a new account as the earlier user.
- `attributes` is an opaque, RP-defined map carried verbatim from `account.attributes`; Prohibitorum does not interpret it.
- `amr` reflects the factors used: `hwk` (WebAuthn), `pwd`+`otp`+`mfa` (password+TOTP), `pat` (a personal access token); a federated sign-in carries the upstream's `amr` when it reports one, else `federated`. Upstream values are passed through unmapped and Prohibitorum does not verify them.
- `auth_time` is the authentication moment; RPs that requested `max_age=N` must verify `now - auth_time <= N`.
- **Scope-gated claims.** `username` / `displayName` / `role` / `attributes` emit only under the `profile` scope; `email` / `email_verified` only under `email`, and only when the account has a primary address — the primary is always verified, so `email_verified` is `true` whenever the pair is emitted, and both claims are omitted when no primary is set (oauth2-proxy and Grafana need the account to have a primary); `groups` only under `groups`; `identities` only under an `identity:<slug>` scope (below). Each block appears identically at `/oauth/userinfo`. The OP advertises `openid`, `profile`, `email`, `offline_access`, `groups` and one `identity:<slug>` per enabled provider in `scopes_supported`, and **rejects** any OIDC client whose `allowed_scopes` contains anything else, including an `identity:<slug>` for a provider that does not exist.
### Linked provider identities: `identity:<slug>`

An application can read the identities the user has linked at an upstream provider, for example their VRChat user ID, with one scope per provider: `identity:<slug>`, where `<slug>` is the provider's identifier. An administrator, or the application's manager, allows the scope on the application; it is then requested at `/authorize` like any other scope. When the application asks for consent, the consent screen names the provider.

```json
"identities": {
  "vrchat": [
    {"sub": "usr_12345678-1234-1234-1234-123456789abc", "name": "Neptune", "profile_url": "https://vrchat.com/home/user/usr_12345678-1234-1234-1234-123456789abc"}
  ]
}
```

- There is one key per granted `identity:<slug>` scope. `[]` means the user has no link there (or the provider is turned off); a missing key means the scope was not granted.
- Each entry has `sub`, the user's identifier at the provider. VRChat and Steam also give `name` and `profile_url`; an OIDC provider gives only `sub`.
- Only links the user has confirmed are listed, oldest first.
- Deleting a provider removes its `identity:<slug>` from every application's allowed scopes and from what users consented to. A refresh token whose grant includes that scope is then refused with `invalid_grant`, its `error_description` naming the provider, and its family is revoked; start a new authorization. A provider re-created with the same slug before the refresh counts as the same provider, so the refresh succeeds.
- The ID token reflects the links when it was issued (including on refresh). `/oauth/userinfo` reads them live, so after the user links a provider, calling it again with the current access token shows the new identity without a new authorization.

### Asking the user to link a provider identity

When your application needs an identity the user has not linked yet, for example their VRChat profile, send the browser to:

```
GET https://auth.example.com/api/prohibitorum/require-identity
    ?client_id=<your client_id>
    &redirect_uri=<one of your registered redirect URIs>
    &providers=vrchat
    [&providers=steam]
    [&id_token_hint=<the ID token you already hold>]
```

- One linked identity at **any** listed provider is enough. If the user already has one, they come straight back to `redirect_uri`. To require several identities, send one request per provider.
- Otherwise they see a page naming your application and the providers, link one (after confirming it is them), and come back to `redirect_uri`. They can also return without linking; your application decides what happens then.
- `redirect_uri` comes back exactly as registered, with no parameters. Read the result yourself: call `/oauth/userinfo` with your current access token (the `identities` claim, requested with `identity:<slug>`, reflects new links at once), or start a new authorization with `prompt=none`.
- With `id_token_hint`, the account it names is used when it is signed in on the browser, even beside other accounts. Otherwise the user is offered to sign in as that account, without signing out the others; nothing is linked to the wrong account. Expired ID tokens are accepted, since the hint only names the account. Without the hint, a browser signed in to several accounts first asks which one to use.
- A request that is malformed or for an unregistered `redirect_uri` ends on Prohibitorum's error page and never returns to your application.

### Forced re-authentication: `prompt=login` / `max_age`

- **`prompt=login`** — the IdP refuses to issue from the existing session and bounces the browser to login; the issued `id_token`'s `auth_time` reflects the fresh authentication. A stale session cannot satisfy it (the mechanism is a single-use freshness nonce keyed on the request).
- **`max_age=N`** — if `now - session.auth_time > N` the IdP re-authenticates before issuing. `max_age=0` always re-authenticates.
- **`prompt=none`** — if (re-)authentication would be required, returns `error=login_required` on the redirect rather than prompting.
- **`prompt=login` + `prompt=none`** is `invalid_request`.

Use these when you need guaranteed-fresh authentication (e.g. before a sensitive operation), then validate the returned `auth_time`.

For a federated account, re-authentication is a new sign-in through its provider. `prompt=login` and `max_age` are not forwarded upstream, so the provider may complete that sign-in from its own session without asking the user again.

### Choosing the account: `prompt=select_account` / `login_hint` / `id_token_hint`

A browser can be signed in to several Prohibitorum accounts at once. When it is, `/oauth/authorize` shows an account chooser listing them, marks the ones that may not use your application, and offers "Use another account". You can steer the choice:

- **`id_token_hint`** — an ID token you hold (expired is fine). If its account is signed in on the browser, it is used without asking. If it is not, the user is asked which account to use, even when only one other account is signed in.
- **`login_hint`** — a username or verified email. If exactly one signed-in account matches, it is used without asking; if none is signed in, the sign-in page fills it in.
- **`prompt=select_account`** — always show the chooser, even with one account. The hints above do not skip it; `login_hint` still fills in the sign-in page behind "Use another account".
- **`prompt=none`** with several accounts and no hint that settles it returns `error=account_selection_required`; with no account signed in it returns `login_required`. With a hint, it returns `login_required` unless the hinted account is signed in, may use your client and has consented to it — including when the hinted account has left the browser and another one is signed in, so silent renewal never switches users.

The tokens are issued for the account the user picked, and the ID token's `sid` is that account's session. The exact order is in [api.md](api.md#which-account-a-protocol-flow-uses).

### Signing in with a PAT (automation clients)

A client with no browser can sign in as a user by sending that user's [Personal Access Token](forward-auth.md#3-personal-access-tokens) to `/oauth/authorize`. The query is the same as for a browser; the token goes in a header:

```
GET https://auth.example.com/oauth/authorize?response_type=code&client_id=…&redirect_uri=…&scope=openid&state=…&code_challenge=…&code_challenge_method=S256
X-Prohibitorum-PAT: prohibitorum_pat_…
```

On success the answer is the usual `302` to the `redirect_uri` with `code`, `state` and `iss`, and the code is redeemed at `/oauth/token` as always. The header selects PAT mode even when it is empty. In that mode browser cookies are ignored and no cookie or Prohibitorum session is created.

A token can only sign in without interaction. It never reaches the login, account chooser or consent pages, so anything that would need one is returned to the application as an error. Errors before the `redirect_uri` is validated, and token failures, are returned directly:

| Situation | Answer |
|-----------|--------|
| Malformed header, unknown, revoked or expired token, missing or disabled owner | `401 invalid_token` with `WWW-Authenticate: Bearer error="invalid_token"` |
| Database error while looking up the token, its owner or its application grant | `503 temporarily_unavailable` |
| Unknown or disabled client, missing or unregistered `redirect_uri` | Same as the browser flow (Prohibitorum's error page) |
| `selected_apps` token that does not list the application, the owner may not use it, or the application is a forward-auth application | `403 access_denied` |
| Rate limit per account | `429 server_error` |
| `prompt=login`, or `max_age` smaller than the token's age | redirect with `login_required` |
| `login_hint` or `id_token_hint` naming another account | redirect with `login_required` |
| `prompt=select_account` | redirect with `account_selection_required` |
| `prompt=consent`, or the client requires consent the owner has not given for every scope | redirect with `consent_required` |
| Maintenance mode refuses the owner | redirect with `temporarily_unavailable` |

The tokens carry the owner as `sub`, `amr` `["pat"]` and `auth_time` set to the token's creation time. There is no `acr` and no `sid`, because no session exists. Revoking or expiring the token, or removing the application from a `selected_apps` token, ends the grant: the code or refresh token it produced is refused with `invalid_grant`. Revocation stops new codes, exchanges and refreshes, with two limits: access tokens already issued stay valid until they expire, and the application's own session (its cookie) is not ended.

Forward-auth applications cannot be signed in to this way; the request is answered with `403 access_denied`, because a PAT reaches them by header at the gateway.

Access policy has no exception for tokens: a PAT cannot sign in to an application its owner cannot use. Prefer a `selected_apps` token with an expiry, and list only the applications the automation needs. This matters most for an application where signing in grants administrator rights, since the token then amounts to an administrator credential.

### PKCE policy: S256 only

Public clients (no secret) always require PKCE, and PKCE is **S256-only** everywhere. A confidential client requires PKCE too by default, but an operator may relax it per client (`require_pkce = false` / `--require-pkce=false`); a relaxed client may authorize without a `code_challenge`. `code_challenge_method=plain` is rejected with `invalid_request` (a DB-level CHECK enforces it, per OAuth 2.1 / RFC 9700). Always send `code_challenge_method=S256`.

### Access token shape (RFC 9068)

Access tokens are signed JWTs with `typ: at+jwt`; resource servers MUST reject any other `typ`. Claims: `iss`, `sub`, `aud` (the issuer), `exp`, `iat`, `jti`, `client_id`, `scope`, and `sid` when the token comes from a sign-in session. Every access token carries the same `aud`, whichever application it was issued to, so a resource server that validates tokens itself MUST also require `client_id` to be its own application's client ID (or one on its own allowlist). Otherwise a token issued to another application is accepted, including one held by a user whom this application's access policy refuses. A resource server that cannot do this check should call `/oauth/introspect` with its own client credentials instead, which reports a token issued to another client as inactive. Introspection reports a token inactive once its sign-in session is revoked, the user withdraws consent or the application's access policy no longer admits the account; a token verified locally stays valid until `exp`. Revocation writes the token's `jti` to `revoked_jti`. Self-validating resource servers should consult `/oauth/introspect` (or a `revoked_jti` snapshot) when a token's identity matters more than its claims.

### Library recommendations

- Go RP: `github.com/zitadel/oidc/v3/pkg/client`. (Any conformant OIDC client library works.)
- Node RP: `openid-client`.
- Python RP: `authlib`.
- Browser SPA: supported. Use a **public client** (no secret) with PKCE; the OP's machine endpoints accept cross-origin requests from any origin (see "Browser apps and CORS" below). Keeping the refresh token in the browser is the app's own risk to carry — when a back-end exists, holding the refresh token there is still recommended.

### Discovery

```
GET /.well-known/openid-configuration
```

Returns endpoint URLs, supported algorithms/scopes, and `authorization_response_iss_parameter_supported=true`. Your client library reads this once at startup and caches it.

---

### Browser apps and CORS

The OP's machine endpoints are callable directly from JavaScript running on any origin. They never read the session cookie — every request carries its own credential (client credentials, PKCE, or bearer token) — so the responses are readable cross-origin without `Access-Control-Allow-Credentials`:

| Endpoint | Methods | Preflight |
|---|---|---|
| `/.well-known/openid-configuration` | GET | 204 |
| `/oauth/jwks` | GET | 204 |
| `/oauth/token` | POST | 204 |
| `/oauth/revoke` | POST | 204 |
| `/oauth/introspect` | POST | 204 |
| `/oauth/userinfo` | GET, POST | 204 |

Actual responses (including errors and 429s) carry `Access-Control-Allow-Origin: *` and expose `WWW-Authenticate` and `Retry-After` to scripts. Preflights answer 204 with the endpoint's methods, `Authorization, Content-Type` as allowed headers, and `Max-Age: 600`. `/oauth/authorize` and `/oidc/logout` are full-page redirects and carry no CORS headers.

The management API under `/api/prohibitorum` is **not** CORS-open: it authenticates by session cookie, so cross-origin writes are refused with `403 cross_origin_request` (see `api.md`). Pages on the Prohibitorum origin itself (and any configured `public_origin`) and non-browser clients (CLI, PAT, server-to-server) are unaffected; pages on other sites, including sibling subdomains, are refused.

Unknown paths under machine-facing roots (`/oauth/`, `/oidc/`, `/saml/`, `/api/`, `/avatar/`, `/.well-known/`, `/branding/`, `/icon/`, `/verify/`) answer `404` as plain text — never the dashboard's HTML shell — so a client probing an endpoint Prohibitorum does not implement (Grafana fetches `{userinfo}/emails` when the userinfo response carries no `email`) sees a real 404 instead of an HTML body that fails to parse as JSON. Every other unknown path serves the dashboard shell for client-side routing.

---

## Pattern B — SAML 2.0 SP

Prohibitorum is a live SAML 2.0 IdP with a GHES-compatible profile. The SP redirects the user to `/saml/sso`; Prohibitorum authenticates (reusing an existing session if present), then auto-POSTs a signed SAML Response to the SP's ACS URL. **Scope:** SP-initiated SSO + IdP-initiated SSO (opt-in) + IdP-local SLO + metadata + the `saml-sp` CLI. Front-channel (multi-SP) SLO and assertion / NameID encryption are **not implemented**.

### IdP coordinates the SP needs

All URLs derive from `configx` `PublicOrigins[0]` (`$ISSUER` — same origin as the OIDC issuer):

| Field | Value |
|---|---|
| IdP `entityID` | `saml.entity_id` if configured, else `$ISSUER` (= `PublicOrigins[0]`). A stable identifier SPs key trust on — need not be reachable; pinning it lets the EntityID survive an origin change. Endpoint URLs below always derive from `$ISSUER`, never from this. |
| IdP metadata | `$ISSUER/saml/metadata` (signed; `validUntil`/`cacheDuration` present) |
| SSO URL (SingleSignOnService) | `$ISSUER/saml/sso` (HTTP-Redirect + HTTP-POST) |
| SLO URL (SingleLogoutService) | `$ISSUER/saml/slo` (HTTP-Redirect + HTTP-POST) |
| IdP-initiated launcher (opt-in) | `$ISSUER/saml/sso/init?sp=<entity_id>&RelayState=<target>` (requires `allow_idp_initiated`) |
| NameID format | `urn:oasis:names:tc:SAML:1.1:nameid-format:persistent` (stable, opaque, per `(account, sp)`; IdP default `saml.default_nameid_format`, overridable per-SP) |
| Signing | `<Response>` AND `<Assertion>` both signed, RSA-SHA256; the IdP's signing cert is published in `/saml/metadata` |
| `WantAuthnRequestsSigned` | `true` |

Point the SP at `$ISSUER/saml/metadata` to import all of the above at once.

### One-time setup — `saml-sp create` CLI (recommended)

The preferred path ingests the SP's own metadata, auto-populating `entity_id`, the AssertionConsumerService endpoint(s), and the signing certificate(s) used to verify the SP's signed AuthnRequests:

```bash
# Ingest the SP's metadata from a file …
prohibitorum saml-sp create \
  --kind ghes \
  --display-name 'GitHub Enterprise (prod)' \
  --metadata-file ./ghes-sp-metadata.xml

# … or fetch it from the SP's metadata URL:
prohibitorum saml-sp create \
  --kind ghes \
  --display-name 'GitHub Enterprise (prod)' \
  --metadata-url https://ghes.example.com/saml/metadata
```

`--kind ghes` installs the GHES attribute profile (USERNAME, administrator, emails, public_keys, gpg_keys — see below) and **forces `require_signed_authn_request=true`**. `--kind generic` (default) is a minimal NameID-only map.

If the SP has no metadata document, register it manually with `--entity-id` and at least one `--acs-url`:

```bash
prohibitorum saml-sp create \
  --kind ghes \
  --entity-id 'https://ghes.example.com' \
  --acs-url 'https://ghes.example.com/saml/consume' \
  --acs-binding 'urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST'
```

Other flags: `--name-id-format` (default SAML 1.1 persistent), `--require-signed-authn-request` (auto-true for `--kind ghes`), `--allow-idp-initiated` (default false; see "IdP-initiated SSO"). Explicit flags override metadata-parsed values. List SPs with `prohibitorum saml-sp list`.

> **Verifying the SP's signed AuthnRequests.** Prohibitorum verifies SP signatures **only** against the cert(s) in `saml_sp_key` (ingested from metadata or loaded manually) — never a cert embedded in the incoming message. Load the SP's signing cert (via `--metadata-*` or the `saml_sp_key` insert below) or signed AuthnRequests are rejected.

### One-time setup — raw SQL (low-level reference)

Equivalent to the CLI, for advanced cases or DB scripting. Covers `saml_sp` (entity ID, NameID format, attribute map, signing requirements), `saml_sp_acs` (one or more AssertionConsumerService endpoints — a child table because SAML Metadata §2.4.4 permits >1), and `saml_sp_key` (the SP's signing certificate(s)).

```sql
INSERT INTO saml_sp (entity_id, display_name, sp_kind, name_id_format, attribute_map, require_signed_authn_request)
VALUES (
  'https://ghes.example.com',
  'GitHub Enterprise (prod)',
  'ghes',
  'urn:oasis:names:tc:SAML:1.1:nameid-format:persistent',
  -- The NameID is a stable opaque *persistent* identifier generated per (account, sp) and
  -- kept in `saml_subject_id`.
  -- This is exactly the ordered JSONB array that `saml-sp create --kind ghes`
  -- installs (see pkg/protocol/saml/attributes.go). Field shape:
  -- {name, name_format, source, multi}; source names an `account` column or an
  -- `account.attributes` JSONB key. NameFormat URIs: basic =
  -- urn:oasis:names:tc:SAML:2.0:attrname-format:basic, uri = …attrname-format:uri.
  '[
    {"name":"USERNAME","name_format":"urn:oasis:names:tc:SAML:2.0:attrname-format:basic","source":"username","multi":false},
    {"name":"administrator","name_format":"urn:oasis:names:tc:SAML:2.0:attrname-format:basic","source":"attributes.administrator","multi":false},
    {"name":"emails","name_format":"urn:oasis:names:tc:SAML:2.0:attrname-format:basic","source":"attributes.emails","multi":true},
    {"name":"urn:oid:1.2.840.113549.1.1.1","name_format":"urn:oasis:names:tc:SAML:2.0:attrname-format:uri","source":"attributes.public_keys","multi":true},
    {"name":"gpg_keys","name_format":"urn:oasis:names:tc:SAML:2.0:attrname-format:basic","source":"attributes.gpg_keys","multi":true}
  ]'::jsonb,
  true
);

INSERT INTO saml_sp_acs (sp_id, idx, binding, location, is_default) VALUES
  ((SELECT id FROM saml_sp WHERE entity_id='https://ghes.example.com'), 0,
   'urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST',
   'https://ghes.example.com/saml/consume', true);

INSERT INTO saml_sp_key (sp_id, use, cert_pem) VALUES
  ((SELECT id FROM saml_sp WHERE entity_id='https://ghes.example.com'), 'signing',
   '-----BEGIN CERTIFICATE-----...-----END CERTIFICATE-----');
```

### GHES-specific notes

GHES is opinionated. Common ways to get it wrong:

1. **Persistent NameID, 1.1 namespace URI.** GHES expects `urn:oasis:names:tc:SAML:1.1:nameid-format:persistent`, not the 2.0 form. The `saml_sp.name_id_format` default is correct.
2. **NameID stability.** GHES re-links accounts when the NameID changes. Prohibitorum generates an opaque 32-byte value on first SSO, persists it in `saml_subject_id(account_id, sp_id)`, and reuses it forever — immune to rename / email change.
3. **Signed AuthnRequests required.** GHES self-signs every AuthnRequest with a 10-year cert. Set `require_signed_authn_request = true` (auto-true when `sp_kind='ghes'`) and load the SP's cert into `saml_sp_key`.
4. **Sign both `<Response>` and `<Assertion>`.** GHES validates the `Destination` attribute only when the `<Response>` is signed. Prohibitorum always signs both.
5. **GHES attribute profile.** `--kind ghes` installs the ordered map in the SQL above: `USERNAME` (basic), `administrator` (basic), `emails` (basic, multi), `public_keys` (`Name="urn:oid:1.2.840.113549.1.1.1"`, URI NameFormat, multi), `gpg_keys` (basic, multi). Multi-valued fields (`multi:true`) emit one `<AttributeValue>` per array element. Sources are `account` columns (`username`), `account.attributes` JSONB keys, `groups` (exposed matching groups), or `email` (the account's primary address; omitted when no primary is set).
6. **`administrator` attribute is fixed.** GHES does not allow renaming it; emitted literally as `administrator` (basic NameFormat), only as the single value `"true"` when `role=='admin'` or `attributes.administrator` is truthy (omitted otherwise).
7. **SessionNotOnOrAfter is honored** by GHES. Set `saml_sp.session_lifetime` for a per-SP override; NULL = IdP default `configx.SAML.SessionLifetime`.
8. **Entity ID and ACS URL format.** GHES uses `entity_id = https://HOSTNAME` and `ACS = https://HOSTNAME/saml/consume`.

### Discovery

```
GET /saml/metadata
```

Returns the IdP `<EntityDescriptor>` XML: an `<IDPSSODescriptor>` with a `<KeyDescriptor use="signing">` per non-retired signing cert, the `SingleSignOnService` and `SingleLogoutService` endpoints (HTTP-Redirect + HTTP-POST), the persistent-1.1 `NameIDFormat`, and `WantAuthnRequestsSigned="true"`. SPs import it once; during key rotation the old cert keeps publishing until its grace window elapses, so SPs that re-fetch see both keys (`configx.SAML.MetadataRotationGrace`, default 7d).

The `<EntityDescriptor>` is **signed** (with the active key) and carries `validUntil` + `cacheDuration` (`configx.SAML.MetadataValidity`), so SPs can integrity-check and cache-bound it. With no active signing key it fails open and serves an unsigned descriptor rather than erroring. The metadata also re-advertises the **HTTP-POST** SSO binding (see "SSO binding").

### SAML SSO behaviors

None require SP-side config beyond what is noted:

- **`ForceAuthn`.** `ForceAuthn="true"` makes the IdP re-authenticate even if a session exists; the assertion's `AuthnInstant` reflects the fresh authentication. (A stale session cannot satisfy it — the freshness check is request-scoped.) `ForceAuthn` + `IsPassive` both true → a `NoPassive` status Response (IsPassive wins, no assertion), per OASIS SAML Core.
- **Several accounts on one browser.** When the browser is signed in to more than one Prohibitorum account, the user picks one on an account chooser before the assertion is built (with `ForceAuthn`, that account then re-authenticates). `IsPassive` cannot show the chooser, so it returns `NoPassive`. Opening the app from the Prohibitorum launcher (IdP-initiated) uses the account of the launcher tab, without asking.
- **`NameIDPolicy/@Format`.** Request **`urn:oasis:names:tc:SAML:1.1:nameid-format:persistent`** (the configured format), **`urn:oasis:names:tc:SAML:2.0:nameid-format:unspecified`**, or omit `NameIDPolicy/@Format` entirely — all proceed to a normal assertion. Any other concrete Format (e.g. `emailAddress`) the IdP cannot produce returns a status Response with `InvalidNameIDPolicy` and NO assertion. GHES uses `persistent` (the default), so it is unaffected.
- **SSO binding: POST and Redirect both work.** `/saml/sso` accepts HTTP-Redirect (DEFLATE + signed query string) and **HTTP-POST** (form `SAMLRequest`, base64, **enveloped** signature). Pick whichever your SP emits.

### IdP-initiated SSO (opt-in)

Launch a session into an SP without an inbound AuthnRequest (app-launcher / dashboard-tile style). **Off by default** (GHES-style posture); enable per SP:

```bash
prohibitorum saml-sp create \
  --kind ghes \
  --display-name 'GitHub Enterprise (prod)' \
  --metadata-file ./ghes-sp-metadata.xml \
  --allow-idp-initiated
```

To enable it on an existing SP, run `prohibitorum saml-sp update --entity-id <entity_id> --allow-idp-initiated`. `update` also requires `--display-name`, and an omitted `--require-signed-authn-request` or `--session-lifetime-secs` resets that field, so repeat the SP's current values (GHES needs `--require-signed-authn-request`). Launcher URL:

```
GET $ISSUER/saml/sso/init?sp=<SP entity_id>&RelayState=<target>
```

- The IdP emits an **unsolicited** signed `<Response>` (no `InResponseTo`) auto-POSTed to the SP's **registered default ACS** — never a request-supplied location (open-redirect guard).
- **`RelayState` passes through verbatim** as the SP's deep-link / target (the Okta / AWS convention).
- An SP without `allow_idp_initiated=true` → **403**.
- Rate-limited per-account + per-SP; audited with `reason=idp_initiated`.

> **Security note.** IdP-initiated SSO is inherently more exposed to login-CSRF / replay than SP-initiated (an unsolicited Response has no `InResponseTo`; SAML Profiles §4.1.5). Mitigations: short assertion validity window, per-(account,SP) SessionIndex, AudienceRestriction, delivery only to the registered default ACS, and the default-off opt-in. Enable it only for SPs that need it.

### Single Logout (SLO)

The SP sends a signed `LogoutRequest` to `$ISSUER/saml/slo` (HTTP-Redirect or HTTP-POST). Prohibitorum verifies the signature against the SP's `saml_sp_key` cert, resolves the `NameID` to the `saml_session` bound at SSO time, revokes **that** Prohibitorum session, and returns a signed `LogoutResponse` to the SP's `SingleLogoutService` response location (from stored metadata; request-supplied locations are never trusted). If the SP was registered without metadata (no known SLO endpoint), the IdP returns a 200 `text/xml` `LogoutResponse` directly.

This is **IdP-local** logout: it terminates the one Prohibitorum session tied to that `saml_session`. It does NOT propagate a front-channel logout to the user's other SPs — coordinated multi-SP sign-out is **not implemented**.

---

## Password + TOTP

The fallback method for users whose devices don't support passkeys, or the legacy path for users in transition. Any account with both a `password_credential` row and a confirmed `totp_credential` row can use this two-step flow; recovery codes substitute for TOTP when the authenticator app is lost.

WebAuthn is **preferred**. Accounts with a passkey should remove password + TOTP via `POST /me/auth/revoke-password-totp` once the passkey works — not auto-enforced (the user might want the fallback during a trial), but the endpoint exists so the dashboard can offer it.

Examples below assume `http://localhost:8080` and the public API prefix `/api/prohibitorum`.

### Two-step login: password → TOTP

```bash
# Step 1 — verify password, receive partial-session token.
curl -X POST http://localhost:8080/api/prohibitorum/auth/password/begin \
  -H 'Content-Type: application/json' \
  -d '{"username":"alice","password":"correct horse battery staple"}'
# 200 OK
# { "partial_session_token": "<43-char base64url>" }
# (KV-backed, single-use, 5-minute TTL, no IP/UA binding.)

# Step 2a — verify TOTP, get session cookie.
curl -X POST http://localhost:8080/api/prohibitorum/auth/totp/verify \
  -H 'Content-Type: application/json' \
  -c cookies.txt \
  -d '{"partial_session_token":"<token>","code":"123456"}'
# 200 OK
# { "redirect": "/", "account": { "accountId": 12, "u": "3fa9" } }
# Set-Cookie: prohibitorum_session_temp=2:...; HttpOnly; SameSite=Lax
# (prohibitorum_session instead when step 1 sent "remember": true; signing in
#  another account later adds it to the same browser, up to the account limit.)
```

The session from step 2a carries `amr=["pwd","otp","mfa"]` (ID tokens project this).

### Recovery: password → recovery code, with optional authenticator reset

After `/auth/password/begin`, the recovery request either signs the user in with the current authenticator unchanged or replaces TOTP and the recovery-code batch atomically. Recovery codes remain excluded from sudo.

**Step 1.** `/auth/password/begin` exactly as normal login (above) — returns a `partial_session_token`.

**Step 2.** Redeem one recovery code for a direct login:

```bash
curl -X POST http://localhost:8080/api/prohibitorum/auth/recovery-code/verify \
  -H 'Content-Type: application/json' \
  -c cookies.txt \
  -d '{"partial_session_token":"<token>","code":"ABCD-1234-EFGH-5678","reset_authenticator":false}'
# 200 OK
# { "redirect": "/" }
# Session AMR: ["pwd","recovery_code","mfa"]
```

To replace the authenticator, the browser generates a 20-byte secret, encodes it as 32-character unpadded RFC 4648 Base32, builds the `otpauth://` URI from `GET /config`, and collects a current code.

```bash
curl -X POST http://localhost:8080/api/prohibitorum/auth/recovery-code/verify \
  -H 'Content-Type: application/json' \
  -c cookies.txt \
  -d '{"partial_session_token":"<token>","code":"ABCD-1234-EFGH-5678","reset_authenticator":true,"totp_secret_base32":"<32-char secret>","totp_code":"123456"}'
# 200 OK
# { "redirect": "/", "recovery_codes": [ ... ] }
# Session AMR: ["pwd","otp","mfa"]
```

The partial token is single-use. Invalid recovery or TOTP input changes no credentials. On success, recovery-code consumption, optional TOTP replacement, and optional recovery-code replacement commit together. A recovery-code sign-in ends every earlier session of the account before the new one starts.

When all codes are consumed, the user or an admin calls `/me/recovery-codes/regenerate` after sudo.

Each attempt at either step is charged to the per-`(account, factor)` count in `auth_throttle` before the credential is checked, with exponential backoff `[0,0,1s,2s,4s,8s,16s,32s,1m,2m,4m,8m,15m]`; a success clears it. Browsers the account never signed in on share one count, and a browser it signed in on keeps its own. A locked count returns `429 Too Many Requests` with `Retry-After: <seconds>` at the TOTP and recovery-code step, and the expensive crypto check is skipped; `/auth/password/begin` answers a lock like a wrong password (`401 bad_credentials`) — no oracle for "is this account currently locked?"

### Setting a password

```bash
# Sudo step-up first (see "Sudo step-up" below). Then:
curl -X POST http://localhost:8080/api/prohibitorum/me/password/set \
  -H 'Content-Type: application/json' \
  -b cookies.txt \
  -d '{"password":"correct horse battery staple"}'
# 204 No Content
```

argon2id-hashes with current `PasswordHashParams`, stamps `password_changed_at`. Idempotent — calling again replaces the hash.

### Setting password + TOTP, or resetting TOTP

```bash
# The browser reads GET /config, generates the secret locally, and displays
# the otpauth URI. First setup must submit password and TOTP together.
curl -X POST http://localhost:8080/api/prohibitorum/me/password-totp/verify \
  -H 'Content-Type: application/json' \
  -b cookies.txt \
  -d '{"password":"correct horse battery staple","secret_base32":"<32-char secret>","code":"123456"}'
# 200 OK
# {
#   "recovery_codes": [
#     "ABCD-1234-EFGH-5678", ... // 10 codes, shown ONCE
#   ]
# }
```

The server verifies the password and candidate TOTP before persisting both factors and recovery codes in one transaction. Invitation and reset enrollments use the same combined fields at `POST /enrollments/{token}/password-totp/verify`; an invitation that requires a local credential completes here too.

`POST /me/totp/verify` is reserved for replacing an existing confirmed authenticator. It requires fresh sudo and accepts `{"secret_base32":"...","code":"123456"}`. A successful reset replaces TOTP and recovery codes atomically.

### Regenerating recovery codes

```bash
# Sudo step-up first. Then:
curl -X POST http://localhost:8080/api/prohibitorum/me/recovery-codes/regenerate \
  -H 'Content-Type: application/json' \
  -b cookies.txt -d '{}'
# 200 OK
# { "recovery_codes": [ ... 10 fresh codes ... ] }
# The prior set is invalidated.
```

### Revoking the password + TOTP fallback

Call this once a passkey is confidently working. Transactionally deletes `password_credential`, `totp_credential`, and all `recovery_code` rows for the account.

```bash
# Sudo step-up first. Then:
curl -X POST http://localhost:8080/api/prohibitorum/me/auth/revoke-password-totp \
  -H 'Content-Type: application/json' \
  -b cookies.txt -d '{}'
# 204 No Content
# Subsequent /auth/password/begin for this account returns 401.
```

## Sudo step-up

Sensitive `/me/*` actions (set password, regenerate recovery codes, revoke fallback factors) require a recent credential proof. Sudo accepts **three** methods — pick whichever the account has: `webauthn`, `password_totp`, and `federation_oidc` (forced upstream re-authentication, for accounts with a linked upstream IdP — including federated-only users with no passkey or password).

**Note.** `recovery_code` is intentionally not a sudo method. It is accepted only by the login recovery endpoint. NIST SP 800-63B-4 §5.2 forbids knowledge factors for reauthentication.

```bash
# Discover available methods + the linked providers offerable for OIDC sudo:
curl http://localhost:8080/api/prohibitorum/me/sudo/methods -b cookies.txt
# 200 OK
# {
#   "methods": ["webauthn", "password_totp", "federation_oidc"],
#   "federationProviders": [{ "slug": "google", "displayName": "Google" }]
# }
# federationProviders lists only the caller's linked, ENABLED upstream IdPs;
# it is [] when the account has none (and federation_oidc is then absent).
```

### Sudo via WebAuthn

```bash
curl -X POST http://localhost:8080/api/prohibitorum/me/sudo/begin \
  -H 'Content-Type: application/json' \
  -b cookies.txt -d '{"method":"webauthn"}'
# 200 OK — returns publicKey assertion options
# (Frontend runs navigator.credentials.get and POSTs the result back.)

curl -X POST http://localhost:8080/api/prohibitorum/me/sudo/complete \
  -H 'Content-Type: application/json' \
  -b cookies.txt \
  -d '<the AuthenticatorAssertionResponse as JSON>'
# 204 No Content; session.sudo_until extended
```

### Sudo via password + TOTP

```bash
curl -X POST http://localhost:8080/api/prohibitorum/me/sudo/begin \
  -H 'Content-Type: application/json' \
  -b cookies.txt -d '{"method":"password_totp"}'
# 204 No Content; the server has stashed the intent

curl -X POST http://localhost:8080/api/prohibitorum/me/sudo/complete \
  -H 'Content-Type: application/json' \
  -b cookies.txt \
  -d '{"current_password":"...","totp_code":"123456"}'
# 204 No Content; session.sudo_until extended
```

`/me/sudo/begin` is rate-limited to 10 requests per minute per session; `/me/sudo/complete` runs through the credential's `auth_throttle` row, so wrong codes burn the exponential-backoff curve like `/auth/totp/verify`. Every successful sudo emits a `credential_event` row with `factor='session'`, `event='sudo_granted'`.

## Upstream OIDC Federation

Federate sign-in to an upstream OIDC provider (Google Workspace, Okta, Keycloak, another Prohibitorum). Prohibitorum is the RP; the upstream is the OP. All three provisioning modes (`auto_provision`, `link_only`, `invite_only` — the last via `POST /enrollments/{token}/start-federation`) work end-to-end.

### One-time setup (admin)

Register an upstream IdP with `prohibitorum upstream-idp` or the admin API. `upstream-idp create` and `rotate-secret` read the client secret from `--client-secret-file <path>`, or from standard input with `--client-secret-file -` (a terminal gets a prompt that does not echo), so the secret never appears in the process list or shell history. For raw SQL, the client secret must be sealed with the helper in `pkg/federation/oidc/secret.go` — do not paste plaintext into the DB.

> **At the upstream**, register both Prohibitorum redirect_uris in the upstream's OAuth client:
> - `…/api/prohibitorum/auth/federation/{slug}/callback`    (sign-in)
> - `…/api/prohibitorum/me/identities/link/{slug}/callback` (account linking)

```sql
-- Pseudocode: the sealed (enc, nonce, key_version) triple comes from
-- oidc.SealClientSecret(plaintext, idpID, dekVersion). In practice this
-- is done from a short Go program or admin CLI, not raw SQL.
INSERT INTO upstream_idp
  (slug, display_name, issuer_url,
   client_id, client_secret_enc, secret_nonce, key_version,
   scopes, mode, require_verified_email, allowed_domains)
VALUES (
  'google',
  'Google Workspace',
  'https://accounts.google.com',
  '1234567890.apps.googleusercontent.com',
  '\xCIPHERTEXT'::bytea,
  '\xNONCE12'::bytea,
  1,
  ARRAY['openid','email','profile'],
  'auto_provision',
  true,
  ARRAY['example.com']
);
```

Modes:

| `mode`            | Behavior on first-seen `(iss, sub)`                              |
|---|---|
| `auto_provision`  | Create a local account from upstream claims, gated by `require_verified_email`, `allowed_domains`, and a username-collision check. `allowed_domains` admits only addresses the upstream marks as verified, whatever `require_verified_email` says. |
| `link_only`       | Reject with `403 link_required` — the user must link from a session they already hold |
| `invite_only`     | Reject `/auth/federation/{slug}/login` directly. Accept the user only when they arrive bearing an admin-minted invite token via `/enrollments/{token}/start-federation`. See "Invite redemption". |

### When the upstream returns no id_token (userinfo fallback)

Some upstreams (GitHub OAuth Apps, most plain OAuth 2.0 servers) return no `id_token` in the token response. In that case Prohibitorum authenticates through the userinfo endpoint instead of the signed ID token:

- The address of the userinfo endpoint comes from discovery (`userinfo_endpoint`) or manual configuration (`endpoints.userinfo`); if neither resolves a userinfo URL, the login fails.
- The upstream subject is read from the `subjectClaim` provider config field (default `sub`). GitHub, whose userinfo carries a numeric `id` instead of a `sub`, works with `"subjectClaim": "id"` — integer values are converted to their exact decimal text.
- `usernameClaim`, `displayNameClaim`, `emailClaim` and `pictureClaim` apply as usual. The avatar is taken directly from the userinfo response, not deferred.
- No ID token means no upstream signature/nonce/audience binding for this login. What remains is PKCE S256, single-use state, and mix-up-resistance checks — the guarantee of a correctly implemented plain OAuth 2.0 client. A provider with `pkceMethod=off` has no such fallback: its token response must carry an ID token, and one without fails the sign-in.
- If the provider requires verified email (`requireVerifiedEmail=true`) and the upstream does not supply `email_verified`, the upstream's address counts as unverified and sign-in is rejected with `email_not_verified`. Providers like GitHub therefore need `requireVerifiedEmail=false` (or an adapter that always provides `email_verified`), and cannot use `allowedDomains` for `auto_provision`, since a domain list admits only verified addresses.
- GitHub discovery at `https://github.com/login/oauth` publishes no `userinfo_endpoint` and its `claims_supported` lists neither username nor email: a GitHub provider additionally needs the manual `endpoints.userinfo` override pointing at `https://api.github.com/user` to be usable.

### Avatar fetch authentication

Providers that serve the `picture` URL only to authenticated clients (an API
gateway in front of the OP, GitHub-style scoped endpoints) can set
`authenticateAvatarFetch: true` — **Admin → Identity Providers → Connection →
"Send the access token when fetching the avatar"**, or
`--authenticate-avatar-fetch` on `upstream-idp create/update`. The sign-in's
access token is then sent as `Authorization: Bearer …` when the callback
downloads the picture, **to whatever avatar URL the provider returns**: the
setting is the operator's explicit instruction to send this token, so enable
it only for providers trusted with it. Go's client keeps the header on a
same-host redirect and drops it when a redirect changes host. A provider
without the setting (or without an access token, as the plain `id_token`
response) always fetches anonymously, and the first avatar fetch for a newly
enrolled account carries no token either — the enrollment path builds its
delivery without one, because the token only lives in callback memory.

### Sign-in response: ID token only (implicit flow)

Each OIDC provider has a **Sign-in response** setting (`responseType` in its config). It defaults to **Authorization code** (`code`). **ID token only** (`id_token`) is an opt-in for upstreams that will not let a server redeem a code for a public client: an app registered for personal Microsoft accounts (Microsoft Live) as a SPA or public client is one. **ID token + access token** (`id_token token`) additionally asks the upstream for an access token on the same response — Microsoft personal accounts support it — so sign-in can read UserInfo (mainly the avatar; see [Avatar fetch authentication](#avatar-fetch-authentication)). Most other upstreams (Keycloak, Authelia, Dex, ZITADEL, Okta) allow only the code flow by default, so leave them on Authorization code.

With either implicit response:

- The authorization request sends the matching `response_type` (`id_token` or `id_token token`) with a `nonce`, and no PKCE and no `code_challenge` (there is no code to bind a verifier to).
- The upstream client must allow that response type. Keycloak calls the switch **Implicit Flow Enabled**; the Microsoft identity platform lists **ID tokens** (and, for the token variant, **Access tokens**) under implicit grant in the app registration's Authentication page. Without it the upstream refuses the sign-in.
- The response parameters come back in the redirect URI **fragment**, so the browser's first request to the callback has an empty query. For that request — and only for a provider set to an implicit response; code-flow and Steam providers answer an empty query with the error redirect — the callback serves a small relay page (its only script is pinned by a `Content-Security-Policy` hash) that moves the fragment parameters into the query and loads the same URL again; only then does the callback carry `id_token` + `state` (+ `access_token`) the server can read. An empty fragment is relayed as `relay=empty` and ends on the error page rather than looping. Without JavaScript the sign-in cannot complete.
- The relayed tokens travel in that second request's query string. A reverse proxy that logs request URLs therefore records them — the id_token with its email and name claims, and for the token variant the access token itself, which is worse (it is a live credential until it expires). They cannot be replayed — the nonce belongs to a flow state the first callback consumes, and the tokens expire within minutes — but treat such access logs as holding credentials and personal data, or drop the query string from the callback path in them.
- Prohibitorum verifies the id_token exactly as it would one from a token response — signature against the provider's JWKS, `iss` against the expected issuer snapshotted at login start, `aud` against the client ID, expiry, nonce, and the signing-alg allowlist — and maps the claims (`usernameClaim`, `displayNameClaim`, `emailClaim`, `pictureClaim`, `email_verified`) straight from the token. No code exchange happens. The identity always comes from the verified id_token, never from UserInfo.
- For `id_token token`, the id_token must carry an `at_hash`, and the access token is checked against it (OIDC Core §3.2.2.5/§3.2.2.10 — the hash is REQUIRED for this response type, because it is the only binding between the two front-channel values): a missing or mismatched hash refuses the sign-in. The verified token lives only in callback memory — never in flow state, logs or the database — and is used exactly like a code-flow access token: as the Bearer credential on the avatar picture fetch when `authenticateAvatarFetch` is on, and for one UserInfo request when the id_token carries no picture. The connection test is the one bounded exception: its record holds the token between its callback and completion steps (never longer than the record's ten-minute TTL, deleted on completion or failure, and never echoed into the result or any log) so the test can run the same at_hash check and UserInfo request login would.
- The flow is fixed when sign-in starts. A callback for a code-flow sign-in ignores an `id_token` or `access_token` parameter, and one for an implicit sign-in never exchanges a `code`, so neither path can be switched from the callback URL.

Saving is refused when an implicit response cannot work: without `openid` in the scopes the upstream issues no id_token, and with a JWKS endpoint of `none` there is nothing to verify one with.

### Login flow

```bash
# 1. User clicks "Sign in with Google" → redirect to:
curl -i 'http://localhost:8080/api/prohibitorum/auth/federation/google/login?return_to=/dashboard'
# 302 Found
# Location: https://accounts.google.com/o/oauth2/v2/auth?client_id=...&code_challenge=...&state=...&nonce=...

# 2. User authenticates with Google. Google bounces back to:
#    http://localhost:8080/api/prohibitorum/auth/federation/google/callback
#      ?code=...&state=...&iss=https://accounts.google.com
# Prohibitorum exchanges the code, validates the ID token, resolves the
# local account, issues a session cookie, and 302s to /dashboard.
# (An identity not yet confirmed is first sent to /welcome, which issues
# the session once the user confirms.)

# 3. The session cookie carries amr=["federated"] (or the upstream's
# amr claim if present). The session looks identical to any other
# Prohibitorum session from this point forward.
curl http://localhost:8080/api/prohibitorum/me -b cookies.txt
# {
#   "id": 42,
#   "username": "alice",
#   "displayName": "Alice Example",
#   ...
# }
```

`return_to` MUST be a relative path starting with `/` (and not `//`); anything else returns `400 invalid_return_to`.

The federation handlers carry no IP-keyed rate limits (client IP is untrustworthy behind NAT / CDN). Replay / brute-force defense lives in PKCE + single-use KV state tokens (`/callback`) and per-account `auth_throttle` rows once a credential failure occurs against a known account. Edge DoS is the reverse proxy / WAF's responsibility — see [`audit.md`](audit.md), "Rate limiting policy".

### Negative cases

```bash
# Unverified upstream email (and require_verified_email=true):
# → 403 { "code": "email_not_verified" }

# Local-username collision:
# → 403 { "code": "username_collision" }

# Upstream rejected the user (e.g. ?error=access_denied):
# → 302 /error?…&federation=<slug> (the upstream description is logged, not shown or audited)

# Invalid return_to:
curl -i 'http://localhost:8080/api/prohibitorum/auth/federation/google/login?return_to=//evil.example/'
# 400 { "code": "invalid_return_to" }

# State token replayed, missing, or cross-namespace (LoginKey/LinkKey):
# → 401 { "code": "federation_state_invalid" }
```

### Invite redemption (federated invites)

An admin mints a per-user invite, optionally bound to a specific IdP, and the invitee redeems it via a dedicated public endpoint that stashes the invite token in federation state so the callback provisions the account atomically. The username and display name come from the upstream claims (same as `auto_provision`); the invite template only carries role + attributes.

```bash
# 1. Admin creates an invite-intent enrollment for the user with
#    POST /api/prohibitorum/invitations.
#    Fields:
#      intent='invite'
#      template_role='user'                   -- 'admin' needs a fresh sudo grant
#      expected_upstream_idp_slug='google'    -- optional; binds to a specific IdP
#      expires_at = now() + interval '7 days' -- short-lived bearer
#
# 2. Admin shares the invite URL with the prospective user. The URL is
#    a bearer capability — anyone who holds it can redeem it, exactly
#    once, before it expires.
https://idp.example.com/enroll/<token>
#
#    The enroll page lists the providers the invite may be redeemed with
#    (bound slug only, or every enabled auto_provision/invite_only IdP) and
#    also offers local credentials (passkey / password+TOTP) when the invite
#    is not provider-bound.

# 3. User picks a provider; the page POSTs to
#    /api/prohibitorum/enrollments/<token>/start-federation and loads the
#    address it answers. A GET is not routed and a cross-site POST is
#    refused (403 cross_origin_request), so a link alone cannot start the
#    flow in someone else's browser.
curl -i -X POST "https://idp.example.com/api/prohibitorum/enrollments/<token>/start-federation" \
  -H 'Content-Type: application/json' -d '{"provider":"google","returnTo":"/me"}'
# 200 OK
# Set-Cookie: __Host-prohibitorum_fed_state=...
# {"redirect":"https://accounts.google.com/o/oauth2/v2/auth?..."}
#
# The enrollment page is served with Referrer-Policy: no-referrer, which
# keeps the invite token out of the upstream's referrer log (defense in
# depth — the token is also short-TTL and single-use by atomic
# ConsumeInviteEnrollment).

# 4. After Google sign-in completes, callback to:
#    /api/prohibitorum/auth/federation/google/callback?code=...&state=...&iss=...
#    The callback notices the EnrollmentToken on FedState and provisions
#    the account inside a single pgx transaction:
#      ConsumeInviteEnrollment(token)      -- atomic UPDATE ... WHERE intent='invite'
#                                            AND consumed_at IS NULL
#      InsertAccount(username/display_name from upstream claims,
#                    role/attributes from the template)
#      InsertAccountIdentity(account_id, upstream_iss, upstream_sub) -- unconfirmed
#      audit Register/Use (tx-scoped Writer)
#    → 302 to /welcome (no session yet — the identity stays unconfirmed).
#
#    After commit: enrollment.consumed_at IS NOT NULL; a new account exists
#    whose username matches the upstream claim; account_identity links it to
#    the upstream (iss, sub) pending confirmation on /welcome.
```

Failure modes (each returns `403 invite_required` with no upstream hop — the federator collapses every "invite not redeemable" branch onto one opaque code so an attacker can't enumerate state):

```bash
# Token is unknown / consumed / expired / wrong-intent / non-federated
# (intent=invite, no provider given, and no expected_upstream_idp_slug):
curl -i -X POST "https://idp.example.com/api/prohibitorum/enrollments/already-redeemed-token/start-federation" \
  -H 'Content-Type: application/json' -d '{"provider":"google"}'
# 403 { "code": "invite_required" }
```

Mid-flight rejections (after the upstream round-trip) collapse onto the same code but audit with distinct `reason:` fields (`invite_consumed_or_expired`, `invite_slug_mismatch`, `username_collision`) for operators to query. A failed redemption rolls the transaction back, so the invite stays redeemable once the underlying problem is fixed.

Notes:

- The provisioning path skips `RequireVerifiedEmail` + `AllowedDomains` by design — the admin minting the invite for this user IS the authorization decision.
- `account.username` and `display_name` come from the upstream `username_claim`/display-name claims. A missing claim surfaces as a server error (provider misconfiguration); an invalid or already-taken username shows the `invalid_username`/`username_collision` error page with the invite still intact — an admin must resolve the cause.
- A provider-bound invite must be redeemed through that provider. A provider-less invite lets the invitee choose any enabled `auto_provision` or `invite_only` IdP; `link_only` IdPs never create accounts and are rejected (`link_only_provision_denied`), and invitation creation refuses to bind one at all (`upstream_idp_link_only`).
- `expected_upstream_idp_slug` is optional. An `intent='invite'` enrollment without it can also be redeemed through the local-credential enrollment flow, and `/start-federation` without `provider` rejects it as `invite_not_federated`.
- Conversely, a provider-bound invite (i.e. `expected_upstream_idp_slug` set) CANNOT be redeemed via the local-credential enrollment path until the provider identity is verified: both `/enrollments/{token}/register/begin` and `/register/complete` reject with `403 enrollment_federation_required` while no verified snapshot for this browser sits on the invite.
- When the invite requires a local credential (`require_local_credential`, or the bound provider has sign-in off), verification stores the identity snapshot on the invite and returns `{"redirect":"/enroll/<token>"}` (302 for OIDC/Steam callbacks, JSON for the VRChat flow verify) — no account, no session. The invitee then completes with a passkey or password+TOTP; that transaction creates the account, the credential, and the confirmed identity together, consuming the invite only then. The snapshot belongs to the browser that verified it: the callback gives that browser an invite-identity cookie, and the enrollment preview and completion from any other browser treat the invite as unverified (a provider-bound invite then needs verifying again; an unbound one completes without the identity). A browser holds one invite verification at a time: verifying a second invite before completing the first means verifying the first again. Snapshots written before migration `061` carry no browser and need verifying again.

### Listing linked identities

```bash
curl http://localhost:8080/api/prohibitorum/me/identities -b cookies.txt
# 200 OK
# [
#   {
#     "id": 17,
#     "idpSlug": "google",
#     "idpDisplayName": "Google Workspace",
#     "upstreamEmail": "alice@example.com",
#     "linkedAt": "2026-05-29T14:22:08Z"
#   }
# ]
```

`upstreamEmail` is `null` when the upstream OP returned no email claim.

### Linking an additional IdP to an existing account

```bash
# 1. Sudo step-up first (link/begin is sudo-gated):
curl -X POST http://localhost:8080/api/prohibitorum/me/sudo/begin \
  -H 'Content-Type: application/json' \
  -b cookies.txt -d '{"method":"webauthn"}'
# ... (run the WebAuthn ceremony, POST /me/sudo/complete) ...

# 2. Kick off the link flow (X-Prohibitorum-Account names the account when
#    several are signed in on the browser):
curl -i -X POST 'http://localhost:8080/api/prohibitorum/me/identities/link/okta/begin' \
  -H 'Content-Type: application/json' \
  -b cookies.txt -c cookies.txt -d '{"returnTo":"/settings/identities"}'
# 200 OK
# {"redirect":"https://example.okta.com/oauth2/.../authorize?..."}
# The browser then navigates to the redirect address.

# 3. User authenticates upstream. Okta bounces to:
#    /api/prohibitorum/me/identities/link/okta/callback?code=...&state=...&iss=...
# Prohibitorum takes the session the link was started from out of the
# browser's signed-in accounts, validates the state matches it
# (session-swap defense), inserts the account_identity row,
# emits a 'link' audit event, and 302s to /settings/identities.
# IMPORTANT: NO new session is issued — the user remains signed in
# under their original session cookie.
```

The link callback is NOT sudo-gated (a second sudo prompt after the upstream round-trip would force re-elevation in the same flow). The original sudo grant at `/begin` is the load-bearing check.

### Unlinking an identity

```bash
# Sudo step-up first. Then:
curl -X POST http://localhost:8080/api/prohibitorum/me/identities/17/unlink \
  -b cookies.txt
# 204 No Content
```

Refuses (`400 last_sign_in_method`) when the identity being removed is the account's *only remaining* sign-in method — the user would be locked out. Enroll a passkey or password+TOTP first.

Unlinking ends the account's other sessions. Unlinking the last identity at a provider also deletes the avatar inherited from it; if that avatar was in use, the account shows none. Addresses verified through the provider stay verified after the identity is unlinked or the provider is deleted; an admin can remove them, and disabling the account is how access ends.

### What goes into the audit log

| Event | Emitted by | Notes |
|---|---|---|
| `federation_oidc:register` | first-time provisioning | per fresh `(iss, sub)`. Auto-provisioned accounts carry `detail->>'mode' = 'auto_provision'` and no reason; invite redemptions carry `detail->>'reason' = 'invite_provisioned'` |
| `federation_oidc:use`      | every successful federated login | re-login claim sync is a `use` event |
| `federation_oidc:fail`     | every structured rejection | `email_not_verified` / `username_collision` / `domain_not_allowed` / `identity_conflict` / `link_required` / `invite_lookup_failed` / `invite_wrong_intent` / `invite_already_consumed` / `invite_expired` / `invite_not_federated` / `no_account_invite_only` / `invite_consumed_or_expired` / `invite_slug_mismatch` / `upstream_error` / `session_swap` / `iss_mismatch_callback` / `token_endpoint_drift` / `code_exchange_failed` / `upstream_identity_unavailable` / `link_conflict` / `account_disabled` |
| `federation_oidc:link`     | self-service link callback success | written by the federator, not the HTTP handler — do not double-audit |
| `federation_oidc:unlink`   | `POST /me/identities/{id}/unlink` 204 | written by the HTTP handler |

### What Prohibitorum does NOT do for upstream identities

- **Refresh upstream tokens.** Prohibitorum does not store the upstream refresh token. Federated users re-authenticate by hitting `/login` again.
- **Upstream sign-out propagation.** Logging out of Prohibitorum does not log the user out of the upstream OP. Back-channel logout is not implemented.
- **Limit trust in a provider's address verification.** An address that an enabled provider reports as verified (through the standard `email` claim) is added to the account as verified without further checks, provided no other account has verified it, and becomes the primary address when the account has none; this applies even when another account holds the same address unverified. Enable only providers whose address verification you trust.
- **Revoke access on provider disable or delete.** Disabling or deleting a provider stops new sign-ins through it. Sessions, the tokens they issued and personal access tokens already created stay valid until they expire or are revoked; to cut them off, revoke the affected accounts' sessions and tokens.

Custom claim-name overrides (`username_claim` / `display_name_claim` / `email_claim` on `upstream_idp`) are honored end-to-end. Defaults are the OIDC standard names (`preferred_username` / `name` / `email`); override only when the upstream ships claims under non-standard keys (e.g. Microsoft Entra ID's `upn`). `email_verified` speaks only for the standard `email` claim, so an address read through any other `email_claim` counts as unverified: such a provider cannot pass `require_verified_email` or `allowed_domains`, and its addresses are never added to an account as verified. A name is matched against the claim keys as spelled first; when no claim carries that exact name, it is evaluated as a [gjson](https://github.com/tidwall/gjson) path, so a value nested inside another claim is addressable (`avatar.large`, `emails.0.email`). Numbers and booleans at the end of a path become text (`67890`, `true`); objects, arrays and null read as absent.

## OIDC OP

The concrete, copy-pasteable downstream OP flow. The request shapes below are the exact params, headers, and form fields the server accepts.

Key facts:

- OP endpoints are mounted at the **issuer root**, NOT under `/api/prohibitorum` (list in Pattern A above).
- **PKCE: public clients must send it; confidential clients default to it (an operator may relax per client); S256-only either way.** `plain` is rejected; `code_challenge_method` must be `S256`.
- **A refresh token is issued only when the `offline_access` scope is granted.** Without it the token response has no `refresh_token`.
- **Who calls what:** a real RP back-end makes the `/oauth/token`, `/oauth/userinfo`, `/oauth/introspect`, `/oauth/revoke` calls (with its client credentials). `/oauth/authorize` is a **browser** redirect requiring the user to already hold a logged-in Prohibitorum **session cookie** — you cannot drive it with a bare curl unless you attach a valid `prohibitorum_session` or `prohibitorum_session_temp` cookie. A no-session `/oauth/authorize` 302s the browser to `Issuer + /login?return_to=<authorize URL>`; a cookie holding several accounts 302s to the account chooser `/choose-account?ticket=…` unless the request names one of them (see "Choosing the account" above).

### 0. Provision a signing key and a client (operator, one-time)

```bash
# Mint an RSA-2048 signing key. The first key (or --activate) becomes
# the active key; it is written to the signing_key table and serves at
# /oauth/jwks. Prints "Generated signing key <kid> (active)".
prohibitorum signing-key generate
#   …optionally: --activate (re-activate an existing kid),
#                --retire <kid> (stamp retired_at).

# Register a confidential client. The 32-byte secret is printed ONCE
# (only the argon2id hash is stored). client_auth_method is
# client_secret, so either credential channel works.
prohibitorum oidc-client create \
  --client-id smoke-rp \
  --display-name "Smoke RP" \
  --redirect-uri https://rp.example.com/rp/callback \
  --post-logout-redirect-uri https://rp.example.com/rp/post-logout \
  --scope openid --scope profile --scope offline_access
# Registered confidential client "smoke-rp"
# Client secret (store this now, it will NOT be shown again):
# <secret>
#
#   …--public        → no secret, client_auth_method=none, PKCE always required
#   …--require-pkce=false → confidential client may authorize without a
#                          code_challenge (explicit per-client opt-in)
#   …--require-consent → /authorize sends the user to the /consent screen
#                        when no stored grant covers the requested scopes
#                        (prompt=none gets error=consent_required instead)

# List clients:
prohibitorum oidc-client list
# client_id   display_name   auth_method            disabled
```

Redirect URIs are matched exactly. A native app or CLI that listens on whichever loopback port it can open registers `http://127.0.0.1/<path>` (or `http://[::1]/<path>`) once; at authorization any port on that address is accepted (RFC 8252 §7.3). `localhost` has no such exception. Registration refuses a relative URI, a fragment, user information, a `*` in the host and `javascript:`/`data:`-style schemes, for redirect and post-logout redirect URIs alike. A native app's private-use scheme (`com.example.app:/callback`) is accepted.

Confirm the key is live:

```bash
curl -s https://auth.example.com/oauth/jwks
# { "keys": [ { "kty":"RSA", "kid":"<thumbprint>", "use":"sig", "alg":"RS256", "n":"…", "e":"AQAB" } ] }
```

### 1. `/oauth/authorize` (browser, session-gated)

The RP redirects the user's browser here. Generate a PKCE pair first: `verifier = base64url(32 random bytes)`, `challenge = base64url(SHA256(verifier))` (no padding).

```
GET https://auth.example.com/oauth/authorize
      ?response_type=code
      &client_id=smoke-rp
      &redirect_uri=https://rp.example.com/rp/callback   (exact match, URL-encoded)
      &scope=openid%20profile%20offline_access
      &state=<random,csrf>
      &nonce=<random>
      &code_challenge=<base64url(sha256(verifier))>
      &code_challenge_method=S256
```

With a valid session cookie attached:

```
302 Found
Location: https://rp.example.com/rp/callback?code=<authcode>&state=<state>&iss=https://auth.example.com
```

`iss` is the RFC 9207 issuer parameter — the RP MUST verify it equals the configured issuer. An **unregistered `redirect_uri` (or unknown client) returns a DIRECT error** (400 `invalid_request`) and never redirects to the unvalidated URI — the open-redirect guard.

### 2. `/oauth/token` — `authorization_code` grant (RP back-end)

`application/x-www-form-urlencoded` body; confidential clients authenticate with **HTTP Basic** (`client_id:client_secret`):

```bash
curl -s -X POST https://auth.example.com/oauth/token \
  -u 'smoke-rp:<client_secret>' \
  -H 'Content-Type: application/x-www-form-urlencoded' \
  --data-urlencode grant_type=authorization_code \
  --data-urlencode code=<authcode> \
  --data-urlencode redirect_uri=https://rp.example.com/rp/callback \
  --data-urlencode code_verifier=<the PKCE verifier from step 1>
# 200 OK
# {
#   "access_token": "<RFC 9068 JWT, typ=at+jwt>",
#   "token_type": "Bearer",
#   "expires_in": 600,
#   "id_token": "<OIDC Core JWT>",
#   "refresh_token": "<opaque; present because offline_access was granted>",
#   "scope": "openid profile offline_access"
# }
```

#### Client authentication channels

A confidential client may authenticate in either of two ways, and the server accepts both for every client — there is no per-client registration of the channel. The same applies to `/oauth/introspect` and `/oauth/revoke`.

**HTTP Basic (`client_secret_basic`)** — what the example above uses. Per RFC 6749 §2.3.1 the client_id and client_secret are each `application/x-www-form-urlencoded`-encoded *before* being joined with a colon and base64'd:

```
Authorization: Basic base64(formUrlEncode(client_id) ":" formUrlEncode(client_secret))
```

Values with no reserved characters encode to themselves, so most credentials need no special handling; `curl -u` and the common RP libraries do the encoding for you. The server always applies the matching decode, so a literal `%` or `+` in a credential must be sent percent-encoded (`%25`, `%2B`). The request body **may** repeat `client_id` as long as it matches the header, and **must not** carry `client_secret`.

**Request body (`client_secret_post`)** — credentials as ordinary form fields, no `Authorization` header:

```bash
curl -s -X POST https://auth.example.com/oauth/token \
  -H 'Content-Type: application/x-www-form-urlencoded' \
  --data-urlencode grant_type=authorization_code \
  --data-urlencode code=<authcode> \
  --data-urlencode redirect_uri=https://rp.example.com/rp/callback \
  --data-urlencode code_verifier=<the PKCE verifier from step 1> \
  --data-urlencode client_id=smoke-rp \
  --data-urlencode client_secret=<client_secret>
```

Public clients (`none`) send `client_id` in the body, no secret at all, and bind the exchange with PKCE. Presenting a secret through both channels at once is rejected (RFC 6749 §2.3), as is any credential from a public client. Every such failure returns `401` `invalid_client` with no distinction between causes.

**Validate the id_token** (the RP does this): fetch `/oauth/jwks`, resolve the key by the token header `kid`, verify the RS256 signature, then check `iss`, `aud == client_id`, `exp > now`, and `nonce ==` the value sent in step 1. The id_token also carries `sub`, `at_hash`, `sid`, `auth_time`, `amr`. The access token is a JWS with JOSE `typ: at+jwt` and a `jti` claim (RFC 9068) — resource servers MUST reject any other `typ`, and MUST require `client_id` to be their own application's (see "Access token shape (RFC 9068)").

### 3. `/oauth/userinfo` (Bearer access token)

```bash
curl -s https://auth.example.com/oauth/userinfo \
  -H 'Authorization: Bearer <access_token>'
# 200 OK
# { "sub": "<uuid, == id_token.sub>", "username": "alice", "displayName": "Alice Smith", ... }
# (profile claims gated by the granted scope; GET or POST both work)
```

A bad / expired / revoked token returns `401` + `WWW-Authenticate: Bearer error="invalid_token"`, as does one whose grant no longer stands: the policy now denies it, consent was withdrawn on a `require_consent` client, its sign-in session was revoked, or its client is disabled.

### 4. `/oauth/introspect` (RFC 7662, RP back-end)

Client-authenticated; a client sees only its **own** tokens. Same Basic auth + form-encoded shape as `/oauth/token`:

```bash
curl -s -X POST https://auth.example.com/oauth/introspect \
  -u 'smoke-rp:<client_secret>' \
  -H 'Content-Type: application/x-www-form-urlencoded' \
  --data-urlencode token=<access_token>
# 200 OK
# { "active": true, "token_type": "access_token", "client_id": "smoke-rp", "sub": "<uuid>", "scope": "...", "exp": ..., "iat": ... }
```

A revoked / unknown / foreign-owned token returns `{ "active": false }` with no further detail, as does one whose grant no longer stands (policy denial, withdrawn consent, revoked sign-in session).

Introspection covers OAuth access and refresh tokens this OP issued, not session cookies. Public clients cannot introspect: a public (`none`-auth) client calling `/oauth/introspect` gets `invalid_client` (401), per RFC 7662 §2.1. A public client may still `/oauth/revoke` its own tokens.

### 5. `/oauth/token` — `refresh_token` grant (rotation)

```bash
curl -s -X POST https://auth.example.com/oauth/token \
  -u 'smoke-rp:<client_secret>' \
  -H 'Content-Type: application/x-www-form-urlencoded' \
  --data-urlencode grant_type=refresh_token \
  --data-urlencode refresh_token=<refresh_token>
# 200 OK — returns a NEW (rotated) refresh_token, a fresh access_token,
# and a re-issued id_token. The OLD refresh_token is now invalid.
```

**Rotation + reuse detection:** each refresh rotates the token. Replaying a **superseded** refresh token is treated as compromise — it returns `400 invalid_grant` AND revokes the whole family, so even the current (rotated) token is immediately dead. The grant also re-checks the account, its sign-in session, the access policy, consent (for `require_consent` clients) and the client instance, and rejects with `invalid_grant` when any of them no longer stands.

**Scopes taken off the client:** each refresh serves only the part of the grant the client is still allowed. A scope removed from the application's allowed scopes is left out of the refreshed tokens and the response's `scope`, and `/oauth/userinfo` and `/oauth/introspect` leave it out of tokens issued before the change. Adding the scope back restores it to existing grants. Once `openid` or `offline_access` is no longer allowed, the refresh is refused with `invalid_grant` and the family is revoked; start a new authorization.

### 6. `/oauth/revoke` (RFC 7009, RP back-end)

```bash
curl -s -o /dev/null -w '%{http_code}\n' -X POST https://auth.example.com/oauth/revoke \
  -u 'smoke-rp:<client_secret>' \
  -H 'Content-Type: application/x-www-form-urlencoded' \
  --data-urlencode token=<access_or_refresh_token>
# 200  (always 200, even for unknown tokens — RFC 7009)
```

Revoking an **access token** writes its `jti` to the `revoked_jti` denylist (so `/userinfo` and `/introspect` reject it immediately; outstanding copies self-expire within `AccessTokenTTL`). Revoking a **refresh token** deletes its family (all descendants die).

### 7. `/oidc/logout` (RP-Initiated Logout 1.0, browser)

```
GET https://auth.example.com/oidc/logout
      ?id_token_hint=<an id_token this OP issued>
      &post_logout_redirect_uri=https://rp.example.com/rp/post-logout   (exact match)
      &state=<optional, echoed back>
```

```
302 Found
Location: https://rp.example.com/rp/post-logout?state=<state>
```

The OP validates the `id_token_hint`'s signature + `iss` (tolerating an expired hint), then **revokes the Prohibitorum session named by the hint's `sid` claim** when the browser making the request is signed in with that session — the user's IdP session is gone. The session cookie is `SameSite=Lax`, so a browser the RP redirects here sends it. A request without that session (for example one sent from the RP's server) revokes nothing and is still redirected. The `post_logout_redirect_uri` must exactly match one of the client's registered `post_logout_redirect_uris`, or the request is rejected directly (no redirect). Front-/back-channel logout to *other* RPs is not implemented.

### Rate limits (per identity, not per IP)

OP endpoints are rate-limited on **identity**, not client IP (client IP is untrustworthy behind NAT / CDN, so no IP-keyed buckets): `/authorize` per `account_id`; `/token` per `client_id`, after the client authenticates; `/userinfo` per `sub`. `/introspect` and `/revoke` have no rate limit, since a resource server may introspect on every request it receives. RPs are machines, so caps are higher than the human-facing auth surfaces. Client authentication on `/token`, `/introspect` and `/revoke` runs argon2id, which shares the server's argon2id slots (see `config.md`, "Password hashing"); when none comes free within 5 seconds the endpoint answers `503 temporarily_unavailable` with `Retry-After: 1`, for known and unknown `client_id`s alike, and the RP should retry. Volumetric / edge DoS remains the reverse-proxy / WAF's responsibility.

### What goes into the audit log

`credential_event` rows are written with **factor `oidc_client`** and a structured `detail->>'reason'`:

| `event` | `reason` | Emitted on |
|---|---|---|
| `use` | `authorize` | every `/oauth/authorize` success |
| `use` | `token_issued` | every `authorization_code` grant |
| `use` | `refresh_rotated` | every successful refresh rotation |
| `use` | `logout` | every `/oidc/logout` |
| `fail` | `refresh_reuse` | a superseded refresh token replayed |
| `fail` | `code_replay` | an authorization code replayed |
| `revoke` | `revoked` | `/oauth/revoke` (access or refresh) |

(plus failure reasons such as `client_auth_failed` / `pkce_failed` / `redirect_uri_mismatch` / `session_revoked` / `consent_withdrawn` / `client_replaced` on the respective error paths).

## Logout

Three coordinated paths:

1. **RP logout (OIDC)**: clear the RP's own session, then 302 to `https://auth.example.com/oidc/logout?id_token_hint=...&post_logout_redirect_uri=https://rp.example.com/`. The `post_logout_redirect_uri` must match a value in `oidc_client.post_logout_redirect_uris`. The Prohibitorum session the hint's `sid` names is revoked when this browser holds it, so that account is signed out; other accounts signed in on the same browser stay signed in. The browser is then bounced back.
2. **Prohibitorum-initiated logout**: the user signs out of the Prohibitorum dashboard; Prohibitorum revokes that account's session (other accounts signed in on the same browser stay signed in, unless the user signs out of all of them at once). The RP's session continues until it detects the user is gone: the next refresh-token grant tied to that session fails with `invalid_grant`, and the session's access tokens are refused at `/oauth/userinfo` and reported inactive by `/oauth/introspect`; a resource server that verifies tokens locally accepts them until `exp`.
3. **SAML SLO (Pattern B)**: a signed `LogoutRequest` to `/saml/slo` revokes the bound Prohibitorum session and returns a signed `LogoutResponse`. This is **IdP-local** — it does NOT propagate a front-channel logout to the user's other SPs (coordinated multi-SP sign-out is not implemented). See Pattern B → "Single Logout (SLO)".

## What Prohibitorum does NOT do for you

- **Authorization decisions.** Prohibitorum hands you `role` + `attributes` (OIDC) or a SAML AttributeStatement. You decide what those mean.
- **Per-resource access control.** No concept of "user X has read access to project Y" — that's RP-local state.
- **User profile data beyond username + display name + attributes.** It's an identity provider, not a user-profile service.

## End-to-end example

A new internal service integrating via Pattern A:

1. Operator inserts a client row for `myapp-prod`.
2. The app's config: `OIDC_ISSUER=https://auth.example.com`, `OIDC_CLIENT_ID=myapp-prod`, `OIDC_REDIRECT_URI=https://myapp.example.com/auth/callback`.
3. The app replaces in-house session middleware with one that: (a) reads its own RP session cookie; (b) if absent, redirects to `/authorize`; (c) on callback, exchanges the code at `/token`, validates the ID token, mints its own RP session cookie keyed by `sub`.
4. The app keys per-user data on `sub`; it never sees a password.

The app goes from "owns the user directory" to "trusts Prohibitorum for identity, owns its domain-specific data."
