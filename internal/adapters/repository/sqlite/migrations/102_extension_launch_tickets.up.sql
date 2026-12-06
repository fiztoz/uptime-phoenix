CREATE TABLE IF NOT EXISTS extension_launch_tickets (
    digest TEXT PRIMARY KEY NOT NULL,
    extension_id TEXT NOT NULL,
    destination_digest TEXT NOT NULL,
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_extension_launch_expiry ON extension_launch_tickets(expires_at);
