-- Previously, a replacement SQLite connection could lose foreign key enforcement.
-- A monitor deleted through that connection could leave its assignment set and
-- members active. Such rows prevent configuration refresh for surviving monitors.
-- Complete the missed ON DELETE CASCADE in the assignment graph only.
DELETE FROM monitor_probe_assignment_history
WHERE monitor_id NOT IN (SELECT id FROM monitors);

DELETE FROM monitor_probe_assignments
WHERE monitor_id NOT IN (SELECT id FROM monitors);

DELETE FROM monitor_probe_assignment_sets
WHERE monitor_id NOT IN (SELECT id FROM monitors);
