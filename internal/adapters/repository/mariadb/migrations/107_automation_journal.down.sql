-- Older releases never read these tables, so dropping them removes no authority.
DROP TABLE IF EXISTS automation_operations;
DROP TABLE IF EXISTS automation_enrollment_targets;
DROP TABLE IF EXISTS automation_enrollments;
ALTER TABLE users DROP COLUMN IF EXISTS privilege_revision;
