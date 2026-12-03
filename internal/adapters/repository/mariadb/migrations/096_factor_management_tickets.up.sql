-- Short-lived, single-use authorization for passkey and TOTP mutations.
-- Only SHA-256 ticket hashes are stored; DELETE with the user and expiry
-- predicates is the replay fence shared by every hub replica.
CREATE TABLE IF NOT EXISTS factor_management_tickets (
    token_hash BINARY(32) NOT NULL PRIMARY KEY,
    user_id BIGINT NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    created_at DATETIME(6) NOT NULL,
    INDEX idx_factor_management_tickets_expiry (expires_at),
    CONSTRAINT fk_factor_management_tickets_user
        FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB;
