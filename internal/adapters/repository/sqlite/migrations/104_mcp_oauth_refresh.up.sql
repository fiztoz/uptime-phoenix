CREATE TABLE IF NOT EXISTS mcp_oauth_refresh_tokens (
    digest TEXT NOT NULL PRIMARY KEY,
    grant_id INTEGER NOT NULL,
    FOREIGN KEY (grant_id) REFERENCES mcp_oauth_grants(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_mcp_refresh_grant ON mcp_oauth_refresh_tokens(grant_id);

INSERT INTO mcp_oauth_refresh_tokens (digest, grant_id)
SELECT g.refresh_digest, g.id FROM mcp_oauth_grants g
WHERE g.refresh_digest IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM mcp_oauth_refresh_tokens r
    WHERE r.digest = g.refresh_digest AND r.grant_id = g.id
);
