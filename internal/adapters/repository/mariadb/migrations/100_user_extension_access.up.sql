-- Administrator-managed extensions and self-service credential capabilities.
ALTER TABLE users ADD COLUMN IF NOT EXISTS can_create_api_keys BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE IF NOT EXISTS user_extension_access (
    user_id BIGINT NOT NULL,
    extension_id VARCHAR(63) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    level VARCHAR(8) CHARACTER SET ascii COLLATE ascii_bin NOT NULL CHECK (level IN ('view', 'read', 'write')),
    granted_by BIGINT NOT NULL,
    granted_at DATETIME(6) NOT NULL,
    PRIMARY KEY (user_id, extension_id),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- Actor zero identifies legacy programmatic updates and migration history.
-- An audit entry survives deletion of the original user or administrator.
CREATE TABLE IF NOT EXISTS user_extension_access_audit (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    user_id BIGINT NOT NULL,
    extension_id VARCHAR(63) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    old_level VARCHAR(8) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    new_level VARCHAR(8) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    granted_by BIGINT NOT NULL,
    granted_at DATETIME(6) NOT NULL
);

INSERT IGNORE INTO user_extension_access (user_id, extension_id, level, granted_by, granted_at)
SELECT id, '*', 'view', 0, updated_at FROM users WHERE can_view_extensions = TRUE;
