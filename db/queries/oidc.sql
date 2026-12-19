-- name: GetOIDCClient :one
SELECT * FROM oidc_client WHERE client_id = $1 AND disabled = false;

-- name: GetOIDCClientAny :one
SELECT * FROM oidc_client WHERE client_id = $1;

-- name: GetOIDCClientAnyForUpdate :one
SELECT * FROM oidc_client WHERE client_id = $1 FOR UPDATE;

-- name: UpdateOIDCClient :one
UPDATE oidc_client SET
  display_name = $2, redirect_uris = $3, post_logout_redirect_uris = $4,
  allowed_scopes = $5, require_pkce = $6, require_consent = $7, disabled = $8
WHERE client_id = $1
RETURNING *;

-- name: UpdateOIDCClientSecret :exec
UPDATE oidc_client SET client_secret_hash = $2 WHERE client_id = $1;

-- name: UpdateOIDCIdentityProjection :one
UPDATE oidc_client
SET principal_source = $2, claim_aliases = $3
WHERE client_id = $1 AND forward_auth_enabled = false
RETURNING *;

-- name: UpdateForwardAuthIdentityProjection :one
UPDATE oidc_client
SET principal_source = $2
WHERE client_id = $1 AND forward_auth_enabled = true
RETURNING *;

-- name: SetOIDCClientDisabled :one
UPDATE oidc_client SET disabled = $2 WHERE client_id = $1 RETURNING *;

-- name: DeleteOIDCClient :execrows
DELETE FROM oidc_client WHERE client_id = $1;

-- name: InsertOIDCClient :one
INSERT INTO oidc_client (
  client_id, display_name, client_secret_hash, redirect_uris,
  post_logout_redirect_uris, allowed_scopes, require_pkce,
  allowed_code_challenge_methods, client_auth_method,
  subject_type, require_consent, access_restricted
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
RETURNING *;

-- name: ListOIDCClients :many
SELECT client_id, display_name, redirect_uris, allowed_scopes,
       client_auth_method, disabled, access_restricted, created_at
FROM oidc_client ORDER BY created_at DESC;

-- name: GetAccountByOIDCSubject :one
SELECT * FROM account WHERE oidc_subject = $1;

-- name: GetActiveSigningKey :one
SELECT * FROM signing_key WHERE use = 'sig' AND status = 'active';

-- name: ListPublishableSigningKeys :many
SELECT * FROM signing_key
WHERE use = 'sig' AND status IN ('pending','active','decommissioning')
ORDER BY created_at DESC;

-- name: ListAllSigningKeys :many
SELECT * FROM signing_key
WHERE use = 'sig'
  AND (sqlc.narg('after_created_at')::timestamptz IS NULL OR (created_at, kid) < (sqlc.narg('after_created_at'), sqlc.narg('after_kid')::text))
ORDER BY created_at DESC, kid DESC
LIMIT sqlc.arg('limit');

-- name: GetSigningKeyByKID :one
SELECT * FROM signing_key WHERE kid = $1;

-- name: InsertPendingSigningKey :one
INSERT INTO signing_key (kid, algorithm, use, public_jwk, x509_cert_pem, private_pem_enc, private_pem_nonce, key_version, status)
VALUES ($1,$2,'sig',$3,$4,$5,$6,$7,'pending')
RETURNING *;

-- name: DemoteActiveSigningKey :exec
UPDATE signing_key
SET status='decommissioning', decommissioned_at=now(), retire_after=$1
WHERE use='sig' AND status='active';

-- name: PromoteSigningKey :one
UPDATE signing_key
SET status='active', activated_at=now()
WHERE kid=$1 AND status='pending'
RETURNING *;

-- name: RetireSigningKey :one
UPDATE signing_key
SET status='decommissioning',
    decommissioned_at=COALESCE(decommissioned_at, now()), retire_after=$2
WHERE kid=$1 AND status IN ('pending','decommissioning')
RETURNING *;

-- name: ReconcileRetiredSigningKeys :execrows
UPDATE signing_key SET status='retired'
WHERE use='sig' AND status='decommissioning'
  AND retire_after IS NOT NULL AND now() >= retire_after;

-- name: InsertRevokedJTI :exec
INSERT INTO revoked_jti (jti, expires_at, reason) VALUES ($1,$2,$3)
ON CONFLICT (jti) DO NOTHING;

-- name: IsJTIRevoked :one
SELECT EXISTS (SELECT 1 FROM revoked_jti WHERE jti = $1);

-- name: PruneExpiredRevokedJTI :exec
DELETE FROM revoked_jti WHERE expires_at < now();

-- name: GetForwardAuthClientByHost :one
SELECT client_id, display_name, access_restricted, disabled, principal_source, created_at
FROM oidc_client
WHERE forward_auth_enabled = true AND forward_auth_host = $1;

-- name: SetForwardAuthConfig :exec
UPDATE oidc_client
SET forward_auth_enabled = $2,
    forward_auth_host = $3,
    principal_source = CASE WHEN $2 THEN 'username' ELSE principal_source END
WHERE client_id = $1;

-- name: ListForwardAuthClients :many
SELECT client_id, display_name, forward_auth_host, access_restricted, disabled, created_at, principal_source
FROM oidc_client
WHERE forward_auth_enabled = true
  AND (
    sqlc.arg('include_all')::boolean
    OR EXISTS (
      SELECT 1 FROM oidc_client_manager m
      WHERE m.client_id = oidc_client.client_id
        AND m.account_id = sqlc.arg('account_id')::int4
    )
  )
  AND (sqlc.narg('after_created_at')::timestamptz IS NULL OR (created_at, client_id) < (sqlc.narg('after_created_at'), sqlc.narg('after_client_id')::text))
ORDER BY created_at DESC, client_id DESC
LIMIT sqlc.arg('limit');

-- name: GetForwardAuthAppByID :one
SELECT client_id, display_name, forward_auth_host, access_restricted, disabled, created_at, principal_source
FROM oidc_client
WHERE client_id = $1 AND forward_auth_enabled = true;

-- name: UpdateForwardAuthApp :one
UPDATE oidc_client
SET display_name = $2, redirect_uris = $3, forward_auth_host = $4
WHERE client_id = $1 AND forward_auth_enabled = true
RETURNING client_id, display_name, forward_auth_host, access_restricted, disabled, created_at, principal_source;

-- name: ListNonForwardAuthOIDCClients :many
SELECT client_id, display_name, redirect_uris, allowed_scopes,
       client_auth_method, disabled, access_restricted, created_at, principal_source, claim_aliases
FROM oidc_client
WHERE forward_auth_enabled = false
  AND (
    sqlc.arg('include_all')::boolean
    OR EXISTS (
      SELECT 1 FROM oidc_client_manager m
      WHERE m.client_id = oidc_client.client_id
        AND m.account_id = sqlc.arg('account_id')::int4
    )
  )
  AND (sqlc.narg('after_created_at')::timestamptz IS NULL OR (created_at, client_id) < (sqlc.narg('after_created_at'), sqlc.narg('after_client_id')::text))
ORDER BY created_at DESC, client_id DESC
LIMIT sqlc.arg('limit');

-- name: SetOIDCClientLaunchURL :exec
UPDATE oidc_client SET launch_url = $2 WHERE client_id = $1;

-- name: RemoveScopeFromOIDCClients :execrows
-- Drops one scope from every client that allows it; used when a provider is
-- deleted so its identity:<slug> scope is not inherited by a later provider
-- created with the same slug.
UPDATE oidc_client
SET allowed_scopes = array_remove(allowed_scopes, sqlc.arg(scope)::text)
WHERE sqlc.arg(scope)::text = ANY(allowed_scopes);
