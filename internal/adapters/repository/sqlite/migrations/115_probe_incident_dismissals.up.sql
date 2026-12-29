-- Resolved regional incidents that an administrator removed from the list. The
-- incident itself stays: late messages from its probe still refer to it.
CREATE TABLE IF NOT EXISTS probe_incident_dismissals (
    source_alert_id TEXT NOT NULL PRIMARY KEY,
    dismissed_at DATETIME NOT NULL,
    FOREIGN KEY (source_alert_id) REFERENCES probe_incidents(source_alert_id) ON DELETE CASCADE
);
