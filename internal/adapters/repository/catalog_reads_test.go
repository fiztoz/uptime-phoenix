package repository_test

import (
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/scheduler"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func TestBoundedCatalogReadPermissions(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) { testCatalogReadPermissions(t, engine) })
	}
}

func testCatalogReadPermissions(t *testing.T, engine string) {
	ctx := services.WithLiveAccess(t.Context())
	f := newProbeRegistryFixture(t, engine)
	var repos repositorySet
	var link ports.MaintenanceWindowMonitorRepository
	var incidents ports.IncidentRepository
	if engine == "sqlite" {
		r := sqlite.NewRepository(f.db)
		repos = sqliteRepositorySet(r)
		link = r.MaintenanceWindowMonitorRepo
		incidents = r.IncidentRepo
	} else {
		r := mariadb.NewRepository(f.db)
		repos = mariadbRepositorySet(r)
		link = r.MaintenanceWindowMonitorRepo
		incidents = r.IncidentRepo
	}
	access := services.NewAccessService(repos.users, repos.userPermissions, repos.monitorGroups, repos.monitors)
	admin, reader := f.user(t), f.user(t)
	a, err := repos.users.GetByID(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	a.IsAdmin = true
	if err = repos.users.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	visible, private := f.monitor(t), f.monitor(t)
	if err = repos.userPermissions.Grant(ctx, &domain.UserPermission{UserID: reader, MonitorID: &visible}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 1, 18, 0, 0, 0, time.UTC)
	maintenance := services.NewMaintenanceService(repos.maintenance, link, scheduler.NewCronEvaluator())
	window := func(name string, start time.Time, monitor int64) int64 {
		t.Helper()
		w := &domain.MaintenanceWindow{UserID: admin, Title: name, Strategy: "single", Active: true, StartDate: start, EndDate: start.Add(30 * time.Minute)}
		if err := maintenance.Create(ctx, w); err != nil {
			t.Fatal(err)
		}
		if err := maintenance.AssignMonitor(ctx, w.ID, monitor); err != nil {
			t.Fatal(err)
		}
		return w.ID
	}
	window("hidden", now, private)
	active := window("live", now.Add(-time.Minute), visible)
	upcoming := window("later", now.Add(time.Hour), visible)
	cron := &domain.MaintenanceWindow{UserID: admin, Title: "Bangkok local 2am", Strategy: "cron", Active: true, CronExpr: "0 2 * * *", Timezone: "Asia/Bangkok", Duration: 45}
	if err = maintenance.Create(ctx, cron); err != nil {
		t.Fatal(err)
	}
	if err = maintenance.AssignMonitor(ctx, cron.ID, visible); err != nil {
		t.Fatal(err)
	}
	filter := services.MaintenancePageFilter{Limit: 1, UpcomingHours: 4}
	rows, next, err := maintenance.ReadMaintenancePage(ctx, access, reader, filter, now)
	if err != nil || len(rows) != 0 || next != active {
		t.Fatalf("empty first schedule page: len=%d next=%d error=%v", len(rows), next, err)
	}
	filter.AfterID = next
	filter.Limit = 5
	rows, next, err = maintenance.ReadMaintenancePage(ctx, access, reader, filter, now)
	if err != nil || len(rows) != 2 || rows[0].ID != upcoming || rows[1].ID != cron.ID || next != 0 {
		t.Fatalf("upcoming schedules: %+v %d %v", rows, next, err)
	}
	rows, _, err = maintenance.ReadMaintenancePage(ctx, access, reader, services.MaintenancePageFilter{Limit: 5, ActiveOnly: true}, now)
	if err != nil || len(rows) != 1 || rows[0].ID != active {
		t.Fatalf("visible live schedules: %+v %v", rows, err)
	}
	rows, _, err = maintenance.ReadMaintenancePage(ctx, access, admin, services.MaintenancePageFilter{Limit: 5, ActiveOnly: true}, now)
	if err != nil || len(rows) != 2 {
		t.Fatalf("admin live schedules: %+v %v", rows, err)
	}
	p := &domain.StatusPage{Slug: "test-catalog", Title: "Fixture", Theme: "auto"}
	if err = repos.statusPages.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	status := services.NewStatusPageService(repos.statusPages, incidents, nil, nil, nil, nil, nil)
	for _, title := range []string{"first", "second", "third"} {
		if err := incidents.Create(ctx, &domain.Incident{StatusPageID: p.ID, Title: title, Style: "info", Active: true}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = status.ReadIncidentPage(ctx, access, reader, 0, 1); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("member incident list: %v", err)
	}
	page, err := status.ReadIncidentPage(ctx, access, admin, 0, 2)
	if err != nil || len(page) != 2 || page[0].Title != "third" || page[1].Title != "second" {
		t.Fatalf("first incident page: %+v %v", page, err)
	}
	page, err = status.ReadIncidentPage(ctx, access, admin, page[1].ID, 2)
	if err != nil || len(page) != 1 || page[0].Title != "first" {
		t.Fatalf("second incident page: %+v %v", page, err)
	}
}
