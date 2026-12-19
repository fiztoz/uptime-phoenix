ALTER TABLE mcp_oauth_grants ADD COLUMN IF NOT EXISTS last_used_at BIGINT NULL;
