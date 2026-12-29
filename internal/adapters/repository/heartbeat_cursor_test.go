package repository_test

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"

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

// The status changes of a window must equal the important rows of the full list,
// newest first, without reading that list.
func TestRecentImportantHeartbeats(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			ctx := t.Context()
			var repos repositorySet
			var reader ports.HeartbeatImportantReader
			if engine == "sqlite" {
				repos, reader = sqliteRepositorySet(sqlite.NewRepository(f.db)), sqlite.NewHeartbeatRepo(f.db)
			} else {
				repos, reader = mariadbRepositorySet(mariadb.NewRepository(f.db)), mariadb.NewHeartbeatRepo(f.db)
			}
			user := &domain.User{Username: "important-user", PasswordHash: "hash", Active: true}
			if err := repos.users.Create(ctx, user); err != nil {
				t.Fatal(err)
			}
			monitor, other := createMonitor(t, ctx, repos, user.ID, "important"), createMonitor(t, ctx, repos, user.ID, "other")
			to := time.Now().UTC().Truncate(time.Second)
			from := to.Add(-40 * 24 * time.Hour)
			save := func(monitorID int64, at time.Time, important bool) {
				t.Helper()
				if err := repos.heartbeats.Save(ctx, &domain.Heartbeat{MonitorID: monitorID, Time: at, Status: domain.StatusUp, Important: important}); err != nil {
					t.Fatal(err)
				}
			}
			save(monitor.ID, from.Add(-time.Second), true)
			save(monitor.ID, from, true)
			for i := range 300 {
				at := from.Add(time.Duration(i+1) * 3 * time.Hour)
				save(monitor.ID, at, i%40 == 0)
				if i%80 == 0 {
					save(monitor.ID, at, true) // same second, so the id decides
				}
				save(other.ID, at, true)
			}
			save(monitor.ID, to, true)
			save(monitor.ID, to.Add(time.Second), true)

			all, err := repos.heartbeats.ListByMonitor(ctx, monitor.ID, from, to)
			if err != nil {
				t.Fatal(err)
			}
			var want []int64
			for _, hb := range slices.Backward(all) {
				if hb.Important {
					want = append(want, hb.ID)
				}
			}
			if len(want) != 14 {
				t.Fatalf("setup has %d status changes, want 14", len(want))
			}
			local := time.FixedZone("UTC+7", 7*3600)
			for _, limit := range []int{0, 1, 5, 14, 100} {
				got, err := reader.ListRecentImportantByMonitor(ctx, monitor.ID, from.In(local), to.In(local), limit)
				if err != nil {
					t.Fatal(err)
				}
				ids := make([]int64, len(got))
				for i, hb := range got {
					ids[i] = hb.ID
				}
				expected := want
				if limit > 0 && limit < len(want) {
					expected = want[:limit]
				}
				if !slices.Equal(ids, expected) {
					t.Errorf("limit %d: ids = %v, want %v", limit, ids, expected)
				}
			}
			if engine != "mariadb" {
				return
			}
			if _, err := f.db.ExecContext(ctx, "ANALYZE TABLE heartbeats"); err != nil {
				t.Fatal(err)
			}
			hook := new(heartbeatSelectHook)
			attachInPlaceQueryHook(f.db, hook)
			if _, err := reader.ListRecentImportantByMonitor(ctx, monitor.ID, from, to, 100); err != nil {
				t.Fatal(err)
			}
			if len(hook.queries) != 1 {
				t.Fatalf("queries = %v, want one", hook.queries)
			}
			var plan string
			if err := f.db.QueryRowContext(ctx, "ANALYZE FORMAT=JSON "+hook.queries[0]).Scan(&plan); err != nil {
				t.Fatal(err)
			}
			if rows := regexp.MustCompile(`"r_rows": ([0-9.]+)`).FindAllStringSubmatch(plan, -1); len(rows) == 0 {
				t.Fatal("no row counts in", plan)
			} else {
				for _, row := range rows {
					if n, err := strconv.ParseFloat(row[1], 64); err != nil || n > 14 {
						t.Errorf("read %v of %d rows (%v), want only the 14 status changes: %s", row[1], len(all), err, plan)
					}
				}
			}
		})
	}
}

// heartbeatSelectHook keeps the statements that read the heartbeats table.
type heartbeatSelectHook struct{ queries []string }

func (*heartbeatSelectHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h *heartbeatSelectHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if strings.HasPrefix(event.Query, "SELECT") && strings.Contains(event.Query, "heartbeats") {
		h.queries = append(h.queries, event.Query)
	}
}
