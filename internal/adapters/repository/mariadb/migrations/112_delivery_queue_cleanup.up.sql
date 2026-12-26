-- The hub looks for the oldest waiting alert every second. This index leads past all
-- alerts that are already sent, failed or dropped.
CREATE INDEX IF NOT EXISTS idx_probe_delivery_status ON probe_delivery_intents (probe_id, status, available_at, created_at, delivery_id);
