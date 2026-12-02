-- Short-lived, single-use authorization for passkey and TOTP mutations.
-- Only SHA-256 ticket hashes are stored; DELETE with the user and expiry
-- predicates is the replay fence shared by every hub replica.
CREATE TABLE IF NOT EXISTS factor_management_tickets (
    token_hash BLOB NOT NULL PRIMARY KEY,
    user_id INTEGER NOT NULL,
    expires_at DATETIME NOT NULL,
    created_at DATETIME NOT NULL,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_factor_management_tickets_expiry
    ON factor_management_tickets(expires_at);
