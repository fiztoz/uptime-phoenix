CREATE TABLE IF NOT EXISTS mcp_oauth_grants (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id INTEGER NOT NULL,
    client_id TEXT NOT NULL,
    redirect_uri TEXT NOT NULL,
    resource TEXT NOT NULL,
    scope TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    code_digest TEXT NOT NULL UNIQUE,
    code_expires_at INTEGER NOT NULL,
    issued_at INTEGER,
    access_digest TEXT UNIQUE,
    refresh_digest TEXT UNIQUE,
    access_expires_at INTEGER,
    expires_at INTEGER,
    revoked_at INTEGER,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    CHECK ((issued_at IS NULL AND access_digest IS NULL AND refresh_digest IS NULL
            AND access_expires_at IS NULL AND expires_at IS NULL)
        OR (issued_at IS NOT NULL AND access_digest IS NOT NULL AND refresh_digest IS NOT NULL
            AND access_expires_at IS NOT NULL AND expires_at IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS idx_mcp_grants_user ON mcp_oauth_grants(user_id, id);
CREATE INDEX IF NOT EXISTS idx_mcp_grants_code_expiry ON mcp_oauth_grants(code_expires_at);
CREATE INDEX IF NOT EXISTS idx_mcp_grants_expiry ON mcp_oauth_grants(expires_at);
