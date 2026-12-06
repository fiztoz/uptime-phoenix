CREATE TABLE IF NOT EXISTS extension_launch_tickets (
    digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
    extension_id VARCHAR(63) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    destination_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    user_id BIGINT NOT NULL,
    expires_at BIGINT NOT NULL,
    CONSTRAINT fk_extension_launch_user FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    INDEX idx_extension_launch_expiry (expires_at)
) ENGINE=InnoDB;
