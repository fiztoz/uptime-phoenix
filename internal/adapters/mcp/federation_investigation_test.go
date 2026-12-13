package mcp

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type federationTestRepository struct {
	*sqlite.Repository
	assignments *sqlite.ProbeAssignmentRepo
	regional    *sqlite.RegionalCommitRepo
}

func newFederationTestRepository(t *testing.T) (*federationTestRepository, *services.AccessService) {
	t.Helper()
	db, err := sqlite.NewDB("file:" + filepath.Join(t.TempDir(), "federation.db") + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := repository.RunMigrations(db.DB, "sqlite"); err != nil {
		t.Fatal(err)
	}
	repos := &federationTestRepository{sqlite.NewRepository(db), sqlite.NewProbeAssignmentRepo(db), sqlite.NewRegionalCommitRepo(db)}
	return repos, services.NewAccessService(repos.UserRepo, repos.UserPermissionRepo, repos.MonitorGroupRepo, repos.MonitorRepo)
}

func seedFederationInvestigation(t *testing.T, repos *federationTestRepository, access *services.AccessService, ownerID, readerID int64) (*services.InvestigationService, int64, int64) {
	t.Helper()
	ctx := t.Context()
	createMonitor := func(name string) int64 {
		t.Helper()
		m := &domain.Monitor{
			UserID: ownerID, Name: name, Type: "http", Interval: 60, Timeout: 5, Active: true,
			Config: map[string]any{"url": "https://fixture.invalid/health"}, AcceptedStatusCodes: []string{"200-299"},
		}
		if err := repos.MonitorRepo.Create(ctx, m); err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	visible, hidden := createMonitor("federation fixture"), createMonitor("hidden federation fixture")
	if err := access.SetPermissions(ctx, readerID, []int64{visible}, nil); err != nil {
		t.Fatal(err)
	}
	beat := &domain.Heartbeat{MonitorID: visible, Time: time.Now().UTC().Add(-time.Minute), Status: domain.StatusUp, Ping: 12}
	if err := repos.HeartbeatRepo.Save(ctx, beat); err != nil {
		t.Fatal(err)
	}
	health := services.NewMonitorHealthService(repos.MonitorRepo, repos.assignments, repos.regional, access)
	health.SetProjections(repos.regional)
	maintenance := services.NewMaintenanceService(repos.MaintenanceRepo, repos.MaintenanceWindowMonitorRepo, nil)
	return services.NewInvestigationService(health, repos.HeartbeatRepo, repos.AlertRepo, maintenance), visible, hidden
}
