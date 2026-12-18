DROP INDEX IF EXISTS idx_mcp_grants_pending;
ALTER TABLE mcp_oauth_grants DROP COLUMN refresh_scheduled_until;
