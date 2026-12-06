package repository_test

import (
	"errors"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func TestSQLiteRepairsAssignmentsOfPreviouslyDeletedMonitor(t *testing.T) {
	ctx := t.Context()
	f := newProbeRegistryFixture(t, "sqlite")
	seedInstallation(t, f)
	keep, remove := f.monitor(t), f.monitor(t)
	for _, id := range []int64{keep, remove} {
		if _, err := f.assignments.InitializeLocal(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	refresh := refreshService(t, f, f.db)
	reader := activationRepo(f, f.db).(ports.LocalAppliedConfigReader)
	original, err := refresh.Refresh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const migration = "100_repair_deleted_monitor_assignments.up.sql"
	// Model an upgrade from the previous release with an already-missed cascade.
	if _, err := f.db.ExecContext(ctx, "DELETE FROM _migrations WHERE filename = ?", migration); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		t.Fatal(err)
	}
	if err := sqlite.NewMonitorRepo(f.db).Delete(ctx, remove); err != nil {
		t.Fatal(err)
	}
	// Earlier cleanup may already have removed a set, leaving only a member
	// or a historical row. The upgrade must recover either case independently.
	if _, err := f.db.ExecContext(ctx, `INSERT INTO monitor_probe_assignments
		(monitor_id, probe_id, generation, active, created_at, updated_at)
		SELECT ?, probe_id, generation, active, created_at, updated_at
		FROM monitor_probe_assignments WHERE monitor_id = ?`, remove+100, remove); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO monitor_probe_assignment_history
		(monitor_id, probe_id, generation, revision, health_policy, started_at)
		SELECT ?, probe_id, generation, revision, health_policy, started_at
		FROM monitor_probe_assignment_history WHERE monitor_id = ?`, remove+200, remove); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		t.Fatal(err)
	}
	if _, err := refresh.Refresh(ctx); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("refresh with orphan membership: %v", err)
	}
	if _, err := reader.ReadAppliedLocal(ctx); !errors.Is(err, domain.ErrInternal) {
		t.Fatalf("capture with orphan membership: %v", err)
	}
	if err := repository.RunMigrations(f.db.DB, "sqlite"); err != nil {
		t.Fatal(err)
	}
	if err := runAlertMigration(t, f, "100_repair_deleted_monitor_assignments", "up"); err != nil {
		t.Fatalf("reapplying the repair: %v", err)
	}
	for _, table := range []string{"monitor_probe_assignment_sets", "monitor_probe_assignments", "monitor_probe_assignment_history"} {
		var ids []int64
		if err := f.db.NewSelect().Table(table).Column("monitor_id").Scan(ctx, &ids); err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 || ids[0] != keep {
			t.Fatalf("%s membership = %v, want only %d", table, ids, keep)
		}
	}
	// A stale snapshot cannot authorize execution until refresh activates one
	// built from the repaired graph. The prior applied receipt remains available.
	if _, err := reader.ReadAppliedLocal(ctx); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("stale applied configuration: %v", err)
	}
	receipt, err := activationRepo(f, f.db).GetReceipt(ctx, domain.LocalProbeID, original.Revision)
	if err != nil || receipt == nil || receipt.SHA256 != original.SHA256 {
		t.Fatalf("old receipt changed: %v", err)
	}
	if _, err := refresh.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	config, err := reader.ReadAppliedLocal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(config.Assignments) != 1 || config.Assignments[0].Monitor.ID != keep {
		t.Fatal("surviving monitor missing from refreshed scheduler configuration")
	}
}
