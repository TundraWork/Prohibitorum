-- +goose Up
-- 059_forward_auth_host_canonical.sql — PHB-202 / PHB-261.
--
-- A forward-auth host is stored and looked up in one canonical form: a
-- lowercase DNS name with no port and no trailing dot. Verify reduces the host
-- the proxy forwards to that form, so a row stored any other way would stop
-- matching; this rewrites the existing rows (and the callback address derived
-- from the host) to it. Two rows that are spellings of one name cannot both be
-- kept under the unique index, and which application should own the name is
-- the operator's call, so the migration stops and names them instead.
-- +goose StatementBegin
DO $$
DECLARE
  clash text;
BEGIN
  SELECT string_agg(client_id || ' (' || forward_auth_host || ')', ', ' ORDER BY client_id)
    INTO clash
  FROM (
    SELECT client_id, forward_auth_host,
           count(*) OVER (PARTITION BY rtrim(lower(regexp_replace(forward_auth_host, ':[0-9]+$', '')), '.')) AS spellings
    FROM oidc_client
    WHERE forward_auth_enabled AND forward_auth_host IS NOT NULL
  ) hosts
  WHERE spellings > 1;
  IF clash IS NOT NULL THEN
    RAISE EXCEPTION 'forward-auth applications share one host under different spellings: %. Change or delete all but one, then restart.', clash;
  END IF;
END $$;
-- +goose StatementEnd

UPDATE oidc_client
SET forward_auth_host = rtrim(lower(regexp_replace(forward_auth_host, ':[0-9]+$', '')), '.'),
    redirect_uris = ARRAY['https://' || rtrim(lower(regexp_replace(forward_auth_host, ':[0-9]+$', '')), '.') || '/.prohibitorum-forward-auth/callback']
WHERE forward_auth_enabled AND forward_auth_host IS NOT NULL
  AND forward_auth_host <> rtrim(lower(regexp_replace(forward_auth_host, ':[0-9]+$', '')), '.');

-- +goose Down
-- The original spellings are not kept; the canonical form is valid under the
-- earlier code too.
SELECT 1;
