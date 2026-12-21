-- Single-use passkey challenges for creating an enrolled key (owner
-- self-enrollment). Only digests are stored.
CREATE TABLE IF NOT EXISTS automation_enrollment_challenges (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_id INTEGER NOT NULL,
    challenge_digest TEXT NOT NULL UNIQUE,
    session_digest TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    spent_at INTEGER,
    CHECK (expires_at > created_at),
    FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_automation_enrollment_challenges_owner ON automation_enrollment_challenges(owner_id, spent_at);
CREATE INDEX IF NOT EXISTS idx_automation_enrollment_challenges_expiry ON automation_enrollment_challenges(expires_at, id);
