package repository_test

import (
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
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
