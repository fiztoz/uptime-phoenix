-- One optional alert channel list per remote probe. A probe without rows here
-- alerts through each monitor's own channels, as before this migration.
CREATE TABLE IF NOT EXISTS probe_alert_channel_settings (
    probe_id TEXT NOT NULL PRIMARY KEY CHECK (probe_id <> 'local'),
    revision INTEGER NOT NULL CHECK (typeof(revision) = 'integer' AND revision > 0),
    FOREIGN KEY (probe_id) REFERENCES probes(id) ON DELETE RESTRICT
);
CREATE TABLE IF NOT EXISTS probe_alert_channels (
    probe_id TEXT NOT NULL,
    notification_id INTEGER NOT NULL,
    include_target BOOLEAN NOT NULL CHECK (typeof(include_target) = 'integer' AND include_target IN (0,1)),
    PRIMARY KEY (probe_id, notification_id),
    FOREIGN KEY (probe_id) REFERENCES probe_alert_channel_settings(probe_id) ON DELETE CASCADE,
    FOREIGN KEY (notification_id) REFERENCES notifications(id) ON DELETE CASCADE
);
