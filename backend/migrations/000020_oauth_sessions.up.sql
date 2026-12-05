-- Upgrade authentication to Feishu/Lark OAuth only:
-- 1. Extend sessions for encrypted OAuth tokens and refresh_token rotation.
-- 2. Extend lark_login_transactions to preserve post-login return paths.
-- 3. Purge legacy non-OAuth sessions and drop retired local/OIDC schema.
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS connector_id text NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS oauth_secrets text NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS refresh_expires_at timestamptz;
ALTER TABLE lark_login_transactions ADD COLUMN IF NOT EXISTS next_path text NOT NULL DEFAULT '';

DELETE FROM sessions WHERE identity_binding_id = '';
DROP TABLE IF EXISTS login_transactions;
ALTER TABLE principals DROP COLUMN IF EXISTS password_hash;
ALTER TABLE principals DROP COLUMN IF EXISTS subject;
UPDATE configs SET data = data - 'auto_provision_users' WHERE kind = 'connectors' AND data ? 'auto_provision_users';
