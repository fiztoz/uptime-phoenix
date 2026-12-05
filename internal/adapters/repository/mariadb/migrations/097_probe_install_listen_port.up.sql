ALTER TABLE probe_install_operations ADD COLUMN listen_port INT NOT NULL DEFAULT 8443 CHECK (listen_port BETWEEN 1024 AND 65535);
