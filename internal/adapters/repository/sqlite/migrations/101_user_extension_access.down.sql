-- Older releases do not enforce scoped extension grants or self-service key restrictions.
DROP TABLE IF EXISTS extension_access_downgrade_guard;
CREATE TABLE extension_access_downgrade_guard (safe INTEGER NOT NULL CHECK (safe = 1));
INSERT INTO extension_access_downgrade_guard SELECT 0 FROM users WHERE can_create_api_keys LIMIT 1;
INSERT INTO extension_access_downgrade_guard SELECT 0 FROM api_keys k JOIN users u ON u.id = k.user_id WHERE NOT u.is_admin LIMIT 1;
INSERT INTO extension_access_downgrade_guard SELECT 0 FROM user_extension_access WHERE extension_id <> '*' OR level <> 'view' LIMIT 1;
DROP TABLE extension_access_downgrade_guard;
DROP TABLE user_extension_access_audit;
DROP TABLE user_extension_access;
ALTER TABLE users DROP COLUMN can_create_api_keys;
