-- +goose Up
-- 062_claim_alias_identity_claims.sql — PHB-208.
--
-- A claim alias adds a claim under a new name; it may no longer replace one
-- that identifies the user or carries their authorization (email,
-- email_verified, preferred_username, username, role, groups, attributes).
-- Aliases stored under those names are removed: issuance re-validates the
-- stored aliases, so leaving them would fail every token and userinfo
-- response for the application.
UPDATE oidc_client
SET claim_aliases = claim_aliases - ARRAY['email','email_verified','preferred_username','username','role','groups','attributes']
WHERE claim_aliases ?| ARRAY['email','email_verified','preferred_username','username','role','groups','attributes'];

-- +goose Down
-- The removed aliases are not recorded.
