-- Stop runtime/config writers before rollback. Export operator intent first.
-- Older releases never read these tables, so every probe returns to each
-- monitor's own channels at its next configuration sync.
DROP TABLE IF EXISTS probe_alert_channels;
DROP TABLE IF EXISTS probe_alert_channel_settings;
