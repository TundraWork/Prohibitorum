-- +goose Up
-- 059_forward_auth_host_canonical.sql — PHB-202 / PHB-261.
--
-- A forward-auth host is stored and looked up in one canonical form: a
-- lowercase DNS name with no port and no trailing dot (the rule of
-- oidc.CanonicalForwardAuthHost). Verify reduces the host the proxy forwards
-- to that form, so a row stored any other way would stop matching; this
-- rewrites the existing rows (and the callback address derived from the host)
-- to it. The default https port is dropped as redundant.
--
-- A row whose host has no canonical form (another port, an underscore, a
-- single label, any character a Traefik rule reads as syntax) keeps its value
-- and is disabled: it cannot be served under the new rule, and the console
-- shows it switched off with its host to correct. Two rows that are
-- spellings of one name cannot both be kept under the unique index, and which
-- application should own the name is the operator's call, so the migration
-- stops and names them instead.
CREATE TEMPORARY TABLE forward_auth_host_059 ON COMMIT DROP AS
SELECT client_id, forward_auth_host AS host, canonical,
       length(canonical) <= 253
         AND canonical ~ '^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$' AS valid
FROM (
  SELECT client_id, forward_auth_host,
         rtrim(lower(regexp_replace(forward_auth_host, ':443$', '')), '.') AS canonical
  FROM oidc_client
  WHERE forward_auth_enabled AND forward_auth_host IS NOT NULL
) hosts;

-- +goose StatementBegin
DO $$
DECLARE
  clash text;
BEGIN
  SELECT string_agg(client_id || ' (' || host || ')', ', ' ORDER BY client_id)
    INTO clash
  FROM (
    SELECT client_id, host, count(*) OVER (PARTITION BY canonical) AS spellings
    FROM forward_auth_host_059
    WHERE valid
  ) spelled
  WHERE spellings > 1;
  IF clash IS NOT NULL THEN
    RAISE EXCEPTION 'forward-auth applications share one host under different spellings: %. Change or delete all but one, then restart.', clash;
  END IF;
END $$;
-- +goose StatementEnd

UPDATE oidc_client c
SET forward_auth_host = h.canonical,
    redirect_uris = ARRAY['https://' || h.canonical || '/.prohibitorum-forward-auth/callback']
FROM forward_auth_host_059 h
WHERE c.client_id = h.client_id AND h.valid AND h.host <> h.canonical;

UPDATE oidc_client c
SET disabled = true
FROM forward_auth_host_059 h
WHERE c.client_id = h.client_id AND NOT h.valid;

-- +goose Down
-- The original spellings are not kept; the canonical form is valid under the
-- earlier code too. Applications disabled for a host with no canonical form
-- stay disabled.
SELECT 1;
