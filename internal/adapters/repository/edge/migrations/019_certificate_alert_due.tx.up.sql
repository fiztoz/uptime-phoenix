-- A certificate threshold can be crossed while no channel is active. Its alert is
-- then still due, and this is the version of the row that says so. Older builds do not
-- know the column. They raise the version with every change, so the mark never outlives
-- one. Existing rows do not record this, so they count as told.
ALTER TABLE edge_cert_alert_state ADD COLUMN alert_due_version INTEGER NOT NULL DEFAULT 0 CHECK (alert_due_version >= 0);
