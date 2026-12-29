package repository_test

import (
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// A local monitor stores one row per check. The reads that answer "what
// happened" must reach the start of the window, and see a status that began
// before it.
func TestInvestigationReadsStatusChangesOfTheWholeWindow(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			ctx := t.Context()
			f := newProbeRegistryFixture(t, engine)
			var repos repositorySet
			if engine == "sqlite" {
				repos = sqliteRepositorySet(sqlite.NewRepository(f.db))
			} else {
				repos = mariadbRepositorySet(mariadb.NewRepository(f.db))
			}
			owner := createUser(t, ctx, repos, "window-reader")
			access := services.NewAccessService(repos.users, repos.userPermissions, repos.monitorGroups, repos.monitors)
			health := services.NewMonitorHealthService(repos.monitors, f.assignments, f.commits, access)
			health.SetProjections(f.projections)
			investigation := services.NewInvestigationService(health, services.NewHeartbeatService(repos.heartbeats, nil), repos.alerts, services.NewMaintenanceService(repos.maintenance, repos.maintenanceLinks, nil))
			now := time.Now().UTC().Truncate(time.Second)
			start := now.Add(-4 * time.Hour)
			// One check a minute from an hour before the window until now.
			add := func(name string, downFrom, downTo int) int64 {
				monitor := createMonitor(t, ctx, repos, owner.ID, name)
				if err := repos.userPermissions.Grant(ctx, &domain.UserPermission{UserID: owner.ID, MonitorID: &monitor.ID}); err != nil {
					t.Fatal(err)
				}
				status := domain.StatusUp
				for minute := -60; minute < 240; minute++ {
					next := domain.StatusUp
					if minute >= downFrom && minute < downTo {
						next = domain.StatusDown
					}
					beat := &domain.Heartbeat{MonitorID: monitor.ID, Time: start.Add(time.Duration(minute) * time.Minute), Status: next, Important: next != status}
					if err := repos.heartbeats.Save(ctx, beat); err != nil {
						t.Fatal(err)
					}
					status = next
				}
				return monitor.ID
			}
			target := add("window-target", 5, 25)
			before := add("window-down-before", -30, 15)
			add("window-later", 200, 210)
			from := start.Format(time.RFC3339)
			timeline, err := investigation.Timeline(ctx, owner.ID, target, from, "", now)
			if err != nil {
				t.Fatal(err)
			}
			want := []services.TimelineEvent{
				{Time: start.Add(239 * time.Minute), Kind: "observation_up"},
				{Time: start.Add(25 * time.Minute), Kind: "observation_up"},
				{Time: start.Add(5 * time.Minute), Kind: "observation_down"},
			}
			if len(timeline.Events) != len(want) || timeline.Truncated {
				t.Fatalf("timeline %+v truncated=%v", timeline.Events, timeline.Truncated)
			}
			for i, event := range timeline.Events {
				if !event.Time.Equal(want[i].Time) || event.Kind != want[i].Kind {
					t.Fatalf("event %d: %+v, want %+v", i, event, want[i])
				}
			}
			related, err := investigation.Related(ctx, access, owner.ID, target, from, "", now)
			if err != nil {
				t.Fatal(err)
			}
			if related.Truncated || len(related.Failures) != 1 || related.Failures[0].MonitorID != before || related.Failures[0].OverlapSeconds != 600 {
				t.Fatalf("related %+v truncated=%v, want monitor %d for 600 s", related.Failures, related.Truncated, before)
			}
		})
	}
}
