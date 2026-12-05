-- Revert the probe-reported running-version evidence. See the MariaDB down
-- migration of the same number.
ALTER TABLE probe_sessions DROP COLUMN reported_generation;
ALTER TABLE probe_sessions DROP COLUMN reported_stream_id;
ALTER TABLE probe_sessions DROP COLUMN reported_agent_version;
