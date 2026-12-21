-- Receipts and the permanent audit record for applied P02 plans.
ALTER TABLE automation_operations ADD COLUMN receipt TEXT;

-- One row per applied plan. No foreign keys: the record outlives the plan's
-- pruning, the key, the enrollment, the monitor and the user.
CREATE TABLE IF NOT EXISTS automation_audit (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    operation_id TEXT NOT NULL UNIQUE,
    owner_id INTEGER NOT NULL,
    approver_id INTEGER NOT NULL,
    initiator_kind TEXT NOT NULL,
    key_id INTEGER NOT NULL,
    enrollment_id INTEGER NOT NULL,
    enrollment_revision INTEGER NOT NULL,
    owner_privilege_revision INTEGER NOT NULL,
    origin TEXT NOT NULL,
    action TEXT NOT NULL,
    target_monitor_id INTEGER,
    target_group_id INTEGER,
    result_monitor_id INTEGER,
    digest TEXT NOT NULL,
    applied_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_automation_audit_owner ON automation_audit(owner_id, id);
