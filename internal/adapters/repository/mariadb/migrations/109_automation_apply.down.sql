-- Older releases cannot apply plans, so dropping these removes no authority.
-- The audit history is lost: export it first if it must be kept.
DROP TABLE IF EXISTS automation_audit;
ALTER TABLE automation_operations DROP COLUMN IF EXISTS receipt;
