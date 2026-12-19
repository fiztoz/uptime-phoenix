DROP INDEX IF EXISTS idx_mcp_grants_pending ON mcp_oauth_grants;
ALTER TABLE mcp_oauth_grants DROP COLUMN IF EXISTS refresh_scheduled_until;
