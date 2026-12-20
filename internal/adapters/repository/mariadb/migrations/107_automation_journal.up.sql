-- P02 storage for MCP key automation. Nothing creates enrollments or plans yet.
-- Every role or capability change bumps the revision and ends enrollments.
ALTER TABLE users ADD COLUMN IF NOT EXISTS privilege_revision BIGINT NOT NULL DEFAULT 0;

-- One enrollment per key, created by its owner. Times are database epoch seconds.
CREATE TABLE IF NOT EXISTS automation_enrollments (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    revision BIGINT NOT NULL DEFAULT 1,
    key_id BIGINT NOT NULL UNIQUE,
    owner_id BIGINT NOT NULL,
    enrolled_by BIGINT NOT NULL,
    owner_privilege_revision BIGINT NOT NULL,
    actions VARCHAR(255) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL,
    revoked_at BIGINT,
    CHECK (enrolled_by = owner_id),
    CHECK (expires_at > created_at),
    FOREIGN KEY (key_id) REFERENCES api_keys(id) ON DELETE CASCADE,
    FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE,
    INDEX idx_automation_enrollments_owner (owner_id, revoked_at)
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS automation_enrollment_targets (
    enrollment_id BIGINT NOT NULL,
    kind VARCHAR(8) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    target_id BIGINT NOT NULL,
    PRIMARY KEY (enrollment_id, kind, target_id),
    CHECK (kind IN ('monitor', 'group')),
    CHECK (target_id > 0),
    FOREIGN KEY (enrollment_id) REFERENCES automation_enrollments(id) ON DELETE CASCADE
) ENGINE=InnoDB;

-- Prepared plans. Key and enrollment IDs are kept without foreign keys so a
-- plan's record outlives a deleted key until its replay retention ends.
CREATE TABLE IF NOT EXISTS automation_operations (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    operation_id CHAR(29) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
    owner_id BIGINT NOT NULL,
    key_id BIGINT NOT NULL,
    enrollment_id BIGINT NOT NULL,
    enrollment_revision BIGINT NOT NULL,
    owner_privilege_revision BIGINT NOT NULL,
    origin VARCHAR(8) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    action VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    schema_version INT NOT NULL,
    request_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    target_monitor_id BIGINT,
    target_group_id BIGINT,
    command TEXT NOT NULL,
    intent_digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    state VARCHAR(24) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    state_version BIGINT NOT NULL DEFAULT 1,
    invalid_reason VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL,
    settled_at BIGINT,
    replay_until BIGINT NOT NULL,
    UNIQUE KEY uq_automation_operations_request (owner_id, key_id, action, request_id),
    INDEX idx_automation_operations_expiry (state, expires_at, id),
    INDEX idx_automation_operations_enrollment (enrollment_id, state),
    INDEX idx_automation_operations_replay (replay_until, id),
    CHECK (state IN ('pending_confirmation', 'cancelled', 'expired', 'invalidated', 'failed_no_effect', 'applied')),
    CHECK ((target_monitor_id IS NULL) + (target_group_id IS NULL) = 1),
    CHECK ((state = 'pending_confirmation') = (settled_at IS NULL)),
    FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE
) ENGINE=InnoDB;
