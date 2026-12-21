-- Single-use passkey challenges for creating an enrolled key (owner
-- self-enrollment). Only digests are stored.
CREATE TABLE IF NOT EXISTS automation_enrollment_challenges (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    owner_id BIGINT NOT NULL,
    challenge_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
    session_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL,
    spent_at BIGINT,
    CHECK (expires_at > created_at),
    FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE,
    INDEX idx_automation_enrollment_challenges_owner (owner_id, spent_at),
    INDEX idx_automation_enrollment_challenges_expiry (expires_at, id)
) ENGINE=InnoDB;
