-- P02 storage for MCP key automation. Nothing creates enrollments or plans yet.
-- Every role or capability change bumps the revision and ends enrollments.
ALTER TABLE users ADD COLUMN privilege_revision INTEGER NOT NULL DEFAULT 0;

-- One enrollment per key, created by its owner. Times are database epoch seconds.
CREATE TABLE IF NOT EXISTS automation_enrollments (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    revision INTEGER NOT NULL DEFAULT 1,
    key_id INTEGER NOT NULL UNIQUE,
    owner_id INTEGER NOT NULL,
    enrolled_by INTEGER NOT NULL,
    owner_privilege_revision INTEGER NOT NULL,
    actions TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    revoked_at INTEGER,
    CHECK (enrolled_by = owner_id),
    CHECK (expires_at > created_at),
    FOREIGN KEY (key_id) REFERENCES api_keys(id) ON DELETE CASCADE,
    FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_automation_enrollments_owner ON automation_enrollments(owner_id, revoked_at);

CREATE TABLE IF NOT EXISTS automation_enrollment_targets (
    enrollment_id INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('monitor', 'group')),
    target_id INTEGER NOT NULL CHECK (target_id > 0),
    PRIMARY KEY (enrollment_id, kind, target_id),
    FOREIGN KEY (enrollment_id) REFERENCES automation_enrollments(id) ON DELETE CASCADE
);

-- Prepared plans. Key and enrollment IDs are kept without foreign keys so a
-- plan's record outlives a deleted key until its replay retention ends.
CREATE TABLE IF NOT EXISTS automation_operations (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    operation_id TEXT NOT NULL UNIQUE,
    owner_id INTEGER NOT NULL,
    key_id INTEGER NOT NULL,
    enrollment_id INTEGER NOT NULL,
    enrollment_revision INTEGER NOT NULL,
    owner_privilege_revision INTEGER NOT NULL,
    origin TEXT NOT NULL,
    action TEXT NOT NULL,
    schema_version INTEGER NOT NULL,
    request_id TEXT NOT NULL,
    target_monitor_id INTEGER,
    target_group_id INTEGER,
    command TEXT NOT NULL,
    intent_digest TEXT NOT NULL,
    digest TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('pending_confirmation', 'cancelled', 'expired', 'invalidated', 'failed_no_effect', 'applied')),
    state_version INTEGER NOT NULL DEFAULT 1,
    invalid_reason TEXT,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    settled_at INTEGER,
    replay_until INTEGER NOT NULL,
    UNIQUE (owner_id, key_id, action, request_id),
    CHECK ((target_monitor_id IS NULL) + (target_group_id IS NULL) = 1),
    CHECK ((state = 'pending_confirmation') = (settled_at IS NULL)),
    FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_automation_operations_expiry ON automation_operations(state, expires_at, id);
CREATE INDEX IF NOT EXISTS idx_automation_operations_enrollment ON automation_operations(enrollment_id, state);
CREATE INDEX IF NOT EXISTS idx_automation_operations_replay ON automation_operations(replay_until, id);
