package repository_test

import (
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func TestHeartbeatCursorBreaksSameSecondTie(t *testing.T) {
	f := newProbeRegistryFixture(t, "sqlite")
	ctx := t.Context()
	repos := sqliteRepositorySet(sqlite.NewRepository(f.db))
	user := &domain.User{Username: "cursor-user", PasswordHash: "hash", Active: true}
	if err := repos.users.Create(ctx, user); err != nil {
		t.Fatal(err)
	}
	monitor := createMonitor(t, ctx, repos, user.ID, "cursor-check")
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	for _, status := range []domain.Status{domain.StatusUp, domain.StatusDown} {
		if err := repos.heartbeats.Save(ctx, &domain.Heartbeat{MonitorID: monitor.ID, Time: at, Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	reader := sqlite.NewHeartbeatRepo(f.db)
	first, err := reader.ListRecentByMonitor(ctx, monitor.ID, at.Add(-time.Hour), at, 1)
	if err != nil || len(first) != 1 {
		t.Fatal(err, first)
	}
	next, err := reader.ListRecentBefore(ctx, monitor.ID, at.Add(-time.Hour), at, first[0].Time, first[0].ID, 1)
	if err != nil || len(next) != 1 || next[0].ID >= first[0].ID || !next[0].Time.Equal(first[0].Time) {
		t.Fatalf("cursor did not keep the older same-second row: first=%+v next=%+v err=%v", first, next, err)
	}
}

// During and after a maintenance window, only the last result before it tells whether an
// outage goes on.
func TestLastConfirmedHeartbeat(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			ctx := t.Context()
			var repos repositorySet
			var reader ports.HeartbeatConfirmedReader
			if engine == "sqlite" {
				repos, reader = sqliteRepositorySet(sqlite.NewRepository(f.db)), sqlite.NewHeartbeatRepo(f.db)
			} else {
				repos, reader = mariadbRepositorySet(mariadb.NewRepository(f.db)), mariadb.NewHeartbeatRepo(f.db)
			}
			user := &domain.User{Username: "confirmed-user", PasswordHash: "hash", Active: true}
			if err := repos.users.Create(ctx, user); err != nil {
				t.Fatal(err)
			}
			monitor, other := createMonitor(t, ctx, repos, user.ID, "confirmed"), createMonitor(t, ctx, repos, user.ID, "other")
			start := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
			save := func(monitorID int64, second int, status domain.Status, important bool) *domain.Heartbeat {
				t.Helper()
				hb := &domain.Heartbeat{MonitorID: monitorID, Time: start.Add(time.Duration(second)*time.Second + 700*time.Millisecond), Status: status, Important: important}
				if err := repos.heartbeats.Save(ctx, hb); err != nil {
					t.Fatal(err)
				}
				return hb
			}
			expect := func(before, want *domain.Heartbeat) {
				t.Helper()
				got, err := reader.GetLastConfirmed(ctx, monitor.ID, before.ID, before.Time)
				if want == nil {
					if !errors.Is(err, ports.ErrNotFound) {
						t.Fatalf("result before the first one: %+v, %v", got, err)
					}
				} else if err != nil || got.ID != want.ID || got.Status != want.Status {
					t.Fatalf("last confirmed result before %d: %+v, %v; want %d", before.ID, got, err, want.ID)
				}
			}
			up := save(monitor.ID, 0, domain.StatusUp, true)
			expect(up, nil)
			down := save(monitor.ID, 1, domain.StatusDown, true)
			expect(down, up)
			save(monitor.ID, 2, domain.StatusDown, false)
			save(other.ID, 3, domain.StatusUp, true)
			expect(save(monitor.ID, 4, domain.StatusMaintenance, true), down)
			save(monitor.ID, 5, domain.StatusMaintenance, false)
			expect(save(monitor.ID, 6, domain.StatusPending, true), down)
			recovered := save(monitor.ID, 7, domain.StatusUp, true)
			expect(recovered, down)
			// MariaDB stores the same time for both.
			expect(save(monitor.ID, 7, domain.StatusDown, true), recovered)
		})
	}
}
