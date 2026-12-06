-- Revert the probe-reported running-version evidence. An older binary never
-- reads or writes these columns; probe detail falls back to "not reported".
ALTER TABLE probe_sessions
    DROP COLUMN IF EXISTS reported_generation,
    DROP COLUMN IF EXISTS reported_stream_id,
    DROP COLUMN IF EXISTS reported_agent_version;
