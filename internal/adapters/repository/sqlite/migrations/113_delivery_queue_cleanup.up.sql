-- The hub looks for the oldest waiting alert every second. This index leads past all
-- alerts that are already sent, failed or dropped.
CREATE INDEX IF NOT EXISTS idx_probe_delivery_status ON probe_delivery_intents (probe_id, status, available_at, created_at, delivery_id);
-- MariaDB already has this one for its foreign key.
CREATE INDEX IF NOT EXISTS idx_probe_delivery_alert ON probe_delivery_intents (source_alert_id);
