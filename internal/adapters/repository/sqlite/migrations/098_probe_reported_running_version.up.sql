-- Probe-reported running-version evidence for remote probes. See the MariaDB
-- migration of the same number for the full rationale: the validated hello's
-- bounded build text, stream identity and connector generation are written
-- together with an accepted authenticated health contact, only while that
-- stream is the probe's active enrollment stream, and a new generation clears
-- them. SQLite cannot enforce the ASCII charset, so the writing adapter applies
-- the visible-ASCII and stream/generation rules itself.
ALTER TABLE probe_sessions ADD COLUMN reported_agent_version TEXT NULL CHECK (reported_agent_version IS NULL OR (length(reported_agent_version) BETWEEN 1 AND 64));
ALTER TABLE probe_sessions ADD COLUMN reported_stream_id TEXT NULL CHECK (reported_stream_id IS NULL OR length(reported_stream_id) = 36);
ALTER TABLE probe_sessions ADD COLUMN reported_generation INTEGER NULL CHECK (reported_generation IS NULL OR reported_generation >= 1);
