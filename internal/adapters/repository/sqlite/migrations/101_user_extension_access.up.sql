-- Administrator-managed extensions and self-service credential capabilities.
ALTER TABLE users ADD COLUMN can_create_api_keys BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE IF NOT EXISTS user_extension_access (
    user_id INTEGER NOT NULL,
    extension_id TEXT NOT NULL,
    level TEXT NOT NULL CHECK (level IN ('view', 'read', 'write')),
    granted_by INTEGER NOT NULL,
    granted_at TIMESTAMP NOT NULL,
    PRIMARY KEY (user_id, extension_id),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- Actor zero identifies legacy programmatic updates and migration history.
-- An audit entry survives deletion of the original user or administrator.
CREATE TABLE IF NOT EXISTS user_extension_access_audit (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id INTEGER NOT NULL,
    extension_id TEXT NOT NULL,
    old_level TEXT NOT NULL,
    new_level TEXT NOT NULL,
    granted_by INTEGER NOT NULL,
    granted_at TIMESTAMP NOT NULL
);

INSERT OR IGNORE INTO user_extension_access (user_id, extension_id, level, granted_by, granted_at)
SELECT id, '*', 'view', 0, updated_at FROM users WHERE can_view_extensions = TRUE;
