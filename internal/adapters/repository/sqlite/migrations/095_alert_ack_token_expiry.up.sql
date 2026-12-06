-- Bound public acknowledgement capabilities independently of alert lifetime.
-- The fail-closed constant default keeps inserts from an older binary expired;
-- current writers always persist an explicit UTC expiry.
ALTER TABLE alerts
    ADD COLUMN ack_token_expires_at TIMESTAMP NOT NULL DEFAULT '1971-01-01 00:00:00';

-- Existing tokens retain only the remainder of a 24-hour window measured from
-- their alert creation; older links become expired immediately on upgrade.
UPDATE alerts
SET ack_token_expires_at = datetime(created_at, '+24 hours');
