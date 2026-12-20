ALTER TABLE mcp_oauth_grants ADD COLUMN IF NOT EXISTS refresh_scheduled_until BIGINT NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_mcp_grants_pending ON mcp_oauth_grants(issued_at, code_expires_at, id);
