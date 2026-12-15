-- 000030_oidc_access.sql
--
-- Who may sign in through OIDC, and with which scope.
--
-- Until now /auth/callback accepted every identity the provider
-- returned and gave it admin scope. oidc_config (000005) grows the four
-- settings the callback now checks (internal/ssopolicy):
--
--   allowed_domains         email domains that may sign in, lower case,
--                           exact match. Empty = nobody may sign in.
--   default_scope           'read' | 'write' | 'admin': the scope of a
--                           signed-in user who is not in admin_emails.
--   admin_emails            exact addresses, lower case, that get admin.
--   require_email_verified  1 = the ID token must carry
--                           email_verified: true. 0 is for providers
--                           that never send the claim (Entra ID).
--
-- The row that exists when this runs reads the defaults: no allowed
-- domain, scope read, verification required. If it is enabled, SSO
-- sign-in is therefore refused (counted in
-- flowscope_auth_oidc_rejected_total{reason="no_allowed_domains"})
-- until an admin adds a domain in Settings -> Auth & tokens -> OIDC
-- SSO, using an admin API token or a session issued before the
-- upgrade. That is deliberate: the alternative is to keep letting
-- everyone in.
--
-- Rollout: an api older than this migration names its columns when it
-- saves oidc_config, so its insert still works, and the row it writes
-- reads the defaults again (ReplacingMergeTree replaces the whole
-- row). Saving OIDC settings from an old api during a rollout
-- therefore blocks sign-in until they are saved again from the new
-- one; it never widens access.
--
-- Forward-only. Re-applying is a no-op.

ALTER TABLE oidc_config
    ADD COLUMN IF NOT EXISTS allowed_domains Array(String) DEFAULT [];

ALTER TABLE oidc_config
    ADD COLUMN IF NOT EXISTS default_scope LowCardinality(String) DEFAULT 'read';

ALTER TABLE oidc_config
    ADD COLUMN IF NOT EXISTS admin_emails Array(String) DEFAULT [];

ALTER TABLE oidc_config
    ADD COLUMN IF NOT EXISTS require_email_verified UInt8 DEFAULT 1;
