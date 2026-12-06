-- Never forget an uncertain host effect or downgrade an upgraded layout silently.
DROP TABLE IF EXISTS probe_upgrade_downgrade_guard;
CREATE TABLE probe_upgrade_downgrade_guard (safe INTEGER NOT NULL CHECK (safe = 1));
INSERT INTO probe_upgrade_downgrade_guard SELECT 0 FROM probe_systemd_upgrades WHERE state NOT IN ('not_started','rolled_back') LIMIT 1;
DROP TABLE probe_upgrade_downgrade_guard;
DROP TABLE probe_systemd_upgrades;
