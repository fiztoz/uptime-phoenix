-- Status over time without the rest of each row. One monitor's rows are spread
-- over the whole table, so reading a month of them fetched a page per row.
CREATE INDEX IF NOT EXISTS idx_monitor_health_history_status ON monitor_health_history (monitor_id, started_at, ended_at, status);
