-- Monotonic id orders successive verified revisions even across clock reversal.
CREATE TABLE IF NOT EXISTS probe_systemd_upgrades (
 id BIGINT PRIMARY KEY AUTO_INCREMENT,
 upgrade_id VARCHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
 operation_id VARCHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL REFERENCES probe_install_operations(operation_id),
 owner_id VARCHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, probe_id VARCHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, stream_id VARCHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 requested_by BIGINT NOT NULL CHECK (requested_by > 0),
 baseline_generation BIGINT NOT NULL CHECK (baseline_generation > 0),
 previous_version VARCHAR(64) NOT NULL, previous_sha VARCHAR(64) NOT NULL, previous_size BIGINT NOT NULL,
 target_version VARCHAR(64) NOT NULL, target_sha VARCHAR(64) NOT NULL, target_size BIGINT NOT NULL,
 deadline_us BIGINT NOT NULL,
 state VARCHAR(16) NOT NULL CHECK (state IN ('queued','issued','confirming','not_started','unknown','verified','rolled_back')),
 nonce VARCHAR(64) UNIQUE
);
CREATE INDEX IF NOT EXISTS idx_systemd_upgrade_install ON probe_systemd_upgrades(operation_id,state,id);
