-- Downgrading must not turn a nondefault install into a default-port identity.
DROP TABLE IF EXISTS probe_install_port_downgrade_guard;
CREATE TABLE probe_install_port_downgrade_guard (port INT NOT NULL CHECK (port = 8443));
INSERT INTO probe_install_port_downgrade_guard (port)
SELECT listen_port FROM probe_install_operations WHERE listen_port <> 8443 LIMIT 1;
DROP TABLE probe_install_port_downgrade_guard;
ALTER TABLE probe_install_operations DROP COLUMN listen_port;
