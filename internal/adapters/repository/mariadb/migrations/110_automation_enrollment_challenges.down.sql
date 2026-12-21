-- Deactivate every key made through enrollment before rolling back: older
-- releases do not know these keys are limited to preparing plans, and a
-- live administrator's active "mcp" key would get their direct admin tools.
UPDATE api_keys SET active = 0 WHERE id IN (SELECT key_id FROM automation_enrollments);
-- Older releases never read this table, so dropping it removes no authority.
DROP TABLE IF EXISTS automation_enrollment_challenges;
