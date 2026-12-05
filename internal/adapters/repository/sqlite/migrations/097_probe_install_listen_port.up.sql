ALTER TABLE probe_install_operations ADD COLUMN listen_port INTEGER NOT NULL DEFAULT 8443 CHECK (typeof(listen_port) = 'integer' AND listen_port BETWEEN 1024 AND 65535);
