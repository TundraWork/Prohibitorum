-- +goose Up
-- 060_upstream_pkce_s256.sql — PHB-271.
--
-- An upstream OIDC sign-in binds the authorization code to its flow with
-- PKCE S256, or, with PKCE off, with the nonce of an ID token verified
-- against the provider's keys. pkceMethod plain binds nothing (the verifier
-- travels in the front channel) and is no longer accepted, and off is no
-- longer accepted where no ID token comes back to verify (JWKS none, or no
-- openid scope). Both move to S256: RFC 7636 4.2 makes
-- S256 mandatory to implement for a server that supports PKCE, and a server
-- that does not support it ignores the extra parameters.
UPDATE upstream_idp
SET provider_config = jsonb_set(provider_config, '{pkceMethod}', '"S256"')
WHERE protocol = 'oidc'
  AND (provider_config->>'pkceMethod' = 'plain'
       OR (provider_config->>'pkceMethod' = 'off'
           AND (provider_config->'endpoints'->>'jwks' = 'none'
                OR NOT coalesce(provider_config->'scopes', '[]'::jsonb) ? 'openid')));

-- +goose Down
-- The earlier method is not recorded; the providers keep S256.
