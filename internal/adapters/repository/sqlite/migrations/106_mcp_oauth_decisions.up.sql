CREATE TABLE IF NOT EXISTS mcp_oauth_decisions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    request_digest TEXT NOT NULL UNIQUE,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mcp_decisions_expiry ON mcp_oauth_decisions(expires_at, id);
