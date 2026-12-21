-- Receipts and the permanent audit record for applied P02 plans.
ALTER TABLE automation_operations ADD COLUMN IF NOT EXISTS receipt TEXT NULL;

-- One row per applied plan. No foreign keys: the record outlives the plan's
-- pruning, the key, the enrollment, the monitor and the user.
CREATE TABLE IF NOT EXISTS automation_audit (
    id BIGINT AUTO_INCREMENT PRIMARY KEY,
    operation_id CHAR(29) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
    owner_id BIGINT NOT NULL,
    approver_id BIGINT NOT NULL,
    initiator_kind VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    key_id BIGINT NOT NULL,
    enrollment_id BIGINT NOT NULL,
    enrollment_revision BIGINT NOT NULL,
    owner_privilege_revision BIGINT NOT NULL,
    origin VARCHAR(8) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    action VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    target_monitor_id BIGINT,
    target_group_id BIGINT,
    result_monitor_id BIGINT,
    digest CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    applied_at BIGINT NOT NULL,
    INDEX idx_automation_audit_owner (owner_id, id)
) ENGINE=InnoDB;
