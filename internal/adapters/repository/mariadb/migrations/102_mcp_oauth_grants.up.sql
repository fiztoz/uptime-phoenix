CREATE TABLE IF NOT EXISTS mcp_oauth_grants (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    user_id BIGINT NOT NULL,
    client_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    redirect_uri TEXT NOT NULL,
    resource TEXT NOT NULL,
    scope VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    code_challenge CHAR(43) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    code_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
    code_expires_at BIGINT NOT NULL,
    issued_at BIGINT,
    access_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin UNIQUE,
    refresh_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin UNIQUE,
    access_expires_at BIGINT,
    expires_at BIGINT,
    revoked_at BIGINT,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    CHECK ((issued_at IS NULL AND access_digest IS NULL AND refresh_digest IS NULL
            AND access_expires_at IS NULL AND expires_at IS NULL)
        OR (issued_at IS NOT NULL AND access_digest IS NOT NULL AND refresh_digest IS NOT NULL
            AND access_expires_at IS NOT NULL AND expires_at IS NOT NULL)),
    INDEX idx_mcp_grants_user (user_id, id),
    INDEX idx_mcp_grants_code_expiry (code_expires_at),
    INDEX idx_mcp_grants_expiry (expires_at)
) ENGINE=InnoDB;
