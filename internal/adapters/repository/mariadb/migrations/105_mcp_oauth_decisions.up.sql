CREATE TABLE IF NOT EXISTS mcp_oauth_decisions (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    request_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
    expires_at BIGINT NOT NULL,
    INDEX idx_mcp_decisions_expiry (expires_at, id)
) ENGINE=InnoDB;
