-- One optional alert channel list per remote probe. A probe without rows here
-- alerts through each monitor's own channels, as before this migration.
CREATE TABLE IF NOT EXISTS probe_alert_channel_settings (
    probe_id VARCHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY CHECK (probe_id <> 'local'),
    revision BIGINT NOT NULL CHECK (revision > 0),
    FOREIGN KEY (probe_id) REFERENCES probes(id) ON DELETE RESTRICT
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS probe_alert_channels (
    probe_id VARCHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    notification_id BIGINT NOT NULL,
    include_target BOOLEAN NOT NULL CHECK (include_target IN (0,1)),
    PRIMARY KEY (probe_id, notification_id),
    FOREIGN KEY (probe_id) REFERENCES probe_alert_channel_settings(probe_id) ON DELETE CASCADE,
    FOREIGN KEY (notification_id) REFERENCES notifications(id) ON DELETE CASCADE
) ENGINE=InnoDB;
