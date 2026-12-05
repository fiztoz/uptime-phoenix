-- Probe-reported running-version evidence for remote probes.
--
-- An authenticated management session proves which build the peer is running
-- twice: the peer's hello carries agent_version and the stream it belongs to,
-- and every accepted health frame then proves that session is still alive. The
-- hub persists that pairing against the connector generation it was admitted
-- under, in the same fenced statement that stamps hub-observed contact (091):
--   reported_agent_version  bounded visible-ASCII build text (1..64 bytes);
--   reported_stream_id      the stream identity the validated hello named;
--   reported_generation     the connector generation that hello belonged to.
-- All three are written together or not at all. They are only written when the
-- report names the live generation and that stream is still the probe's active
-- stream in probe_connections (a confirmed stream reset rewrites it), so a
-- stale session or a retired stream leaves them absent. Acquiring a new
-- generation clears them, so an older report never carries over; release
-- freezes them like the reported queue (092).
--
-- They are self-reported display evidence, never authentication, admission,
-- readiness or alert input. A reader that wants running-version proof must also
-- join these columns to the live connection row and an unexpired connector
-- lease; the columns alone prove nothing about the current connection.
--
-- The visible-ASCII rule and the stream/generation match are enforced by the
-- writing adapter; the column checks keep the stored form bounded. NULL means
-- the probe has not reported since this migration, or the current generation
-- has not reported yet; existing rows are not backfilled.
ALTER TABLE probe_sessions
    ADD COLUMN IF NOT EXISTS reported_agent_version VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL CHECK (reported_agent_version IS NULL OR CHAR_LENGTH(reported_agent_version) BETWEEN 1 AND 64),
    ADD COLUMN IF NOT EXISTS reported_stream_id VARCHAR(36) CHARACTER SET ascii COLLATE ascii_bin NULL CHECK (reported_stream_id IS NULL OR CHAR_LENGTH(reported_stream_id) = 36),
    ADD COLUMN IF NOT EXISTS reported_generation BIGINT NULL CHECK (reported_generation IS NULL OR reported_generation >= 1);
