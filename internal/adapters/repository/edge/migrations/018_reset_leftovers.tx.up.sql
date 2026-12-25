-- Older versions left these rows behind when the operator reset the stream. They
-- describe checks and alerts that are only in the archive now, and they stopped
-- the probe from recording the same databases again.
DELETE FROM edge_condition_state WHERE NOT EXISTS (
    SELECT 1 FROM edge_regional_state s WHERE s.monitor_id = edge_condition_state.monitor_id AND s.generation = edge_condition_state.generation)
 OR alert_source_id <> '' AND NOT EXISTS (
    SELECT 1 FROM edge_alerts a WHERE a.source_alert_id = edge_condition_state.alert_source_id);
