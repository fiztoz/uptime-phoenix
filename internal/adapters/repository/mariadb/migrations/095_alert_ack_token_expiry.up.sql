-- Bound public acknowledgement capabilities independently of alert lifetime.
-- Existing tokens retain only the remainder of a 24-hour window measured from
-- their alert creation; older links become expired immediately on upgrade.
ALTER TABLE alerts
    ADD COLUMN IF NOT EXISTS ack_token_expires_at TIMESTAMP NULL DEFAULT NULL AFTER ack_token;

-- Preserve updated_at while backfilling because MariaDB otherwise applies its
-- ON UPDATE behavior and makes old alerts look newly changed.
UPDATE alerts
SET ack_token_expires_at = DATE_ADD(created_at, INTERVAL 24 HOUR),
    updated_at = updated_at
WHERE ack_token_expires_at IS NULL;

ALTER TABLE alerts
    MODIFY COLUMN ack_token_expires_at TIMESTAMP NOT NULL;
