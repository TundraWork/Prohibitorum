-- +goose Up
-- 061_invite_identity_browser.sql — PHB-207.
--
-- The verified-identity snapshot on an invitation records a digest of the
-- browser that completed the upstream sign-in. Only that browser can turn
-- the snapshot into an account: the invitation's bearer cannot claim an
-- identity someone else verified. A snapshot written before this column has
-- no browser and is verified again.
ALTER TABLE enrollment ADD COLUMN federated_browser_digest text;

-- +goose Down
ALTER TABLE enrollment DROP COLUMN federated_browser_digest;
