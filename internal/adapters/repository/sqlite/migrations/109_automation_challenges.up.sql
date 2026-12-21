-- Single-use approval challenges for P02 plans. Only digests are stored.
-- Nothing issues or consumes them yet.
CREATE TABLE IF NOT EXISTS automation_challenges (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    operation_row_id INTEGER NOT NULL,
    owner_id INTEGER NOT NULL,
    challenge_digest TEXT NOT NULL UNIQUE,
    operation_digest TEXT NOT NULL,
    session_digest TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    spent_at INTEGER,
    CHECK (expires_at > created_at),
    FOREIGN KEY (operation_row_id) REFERENCES automation_operations(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_automation_challenges_operation ON automation_challenges(operation_row_id, spent_at);
CREATE INDEX IF NOT EXISTS idx_automation_challenges_expiry ON automation_challenges(expires_at, id);
