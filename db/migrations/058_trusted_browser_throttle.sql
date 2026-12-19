-- +goose Up
-- 058_trusted_browser_throttle.sql — PHB-245 / PHB-201.
--
-- A browser that has signed in to an account keeps its own failure count for
-- that account, so failures from elsewhere cannot lock the owner out on a
-- browser they already use. trusted_browser records which browsers (by the
-- SHA-256 of their HttpOnly browser cookie) have signed in to which account.
-- auth_throttle gains the bucket the count belongs to: '' for every browser
-- that has not signed in to the account, the browser digest otherwise.
-- last_attempt_at lets a count that saw no attempt for the quiet period start
-- over.
CREATE TABLE trusted_browser (
  account_id   integer NOT NULL REFERENCES account(id) ON DELETE CASCADE,
  browser_hash text NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  last_seen_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (account_id, browser_hash)
);

ALTER TABLE auth_throttle ADD COLUMN bucket text NOT NULL DEFAULT '';
ALTER TABLE auth_throttle ADD COLUMN last_attempt_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE auth_throttle DROP CONSTRAINT auth_throttle_pkey;
ALTER TABLE auth_throttle ADD PRIMARY KEY (account_id, factor, bucket);

-- +goose Down
DELETE FROM auth_throttle WHERE bucket <> '';
ALTER TABLE auth_throttle DROP CONSTRAINT auth_throttle_pkey;
ALTER TABLE auth_throttle ADD PRIMARY KEY (account_id, factor);
ALTER TABLE auth_throttle DROP COLUMN last_attempt_at;
ALTER TABLE auth_throttle DROP COLUMN bucket;
DROP TABLE trusted_browser;
