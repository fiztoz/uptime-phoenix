-- Single-use approval challenges for P02 plans. Only digests are stored.
-- Nothing issues or consumes them yet.
CREATE TABLE IF NOT EXISTS automation_challenges (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    operation_row_id BIGINT NOT NULL,
    owner_id BIGINT NOT NULL,
    challenge_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
    operation_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    session_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL,
    spent_at BIGINT,
    CHECK (expires_at > created_at),
    FOREIGN KEY (operation_row_id) REFERENCES automation_operations(id) ON DELETE CASCADE,
    INDEX idx_automation_challenges_operation (operation_row_id, spent_at),
    INDEX idx_automation_challenges_expiry (expires_at, id)
) ENGINE=InnoDB;
