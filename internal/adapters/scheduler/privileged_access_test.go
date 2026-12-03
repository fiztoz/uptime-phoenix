package scheduler

import (
	"context"
	"log/slog"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type privilegedAccessChecker struct {
	calls int
}

func (c *privilegedAccessChecker) Type() string                  { return "privileged-access-test" }
func (c *privilegedAccessChecker) Validate(map[string]any) error { return nil }
func (c *privilegedAccessChecker) Check(context.Context, map[string]any) (ports.CheckResult, error) {
	c.calls++
	return ports.CheckResult{Status: domain.StatusUp}, nil
}

func executeScheduledCheck(t *testing.T, mode string, repo *mockMonitorRepo, access *services.AccessService, queued *domain.Monitor) int {
	t.Helper()
	heartbeats := newMockHeartbeatRepo()
	checker := &privilegedAccessChecker{}
	checkerFn := func(string) (ports.Checker, bool) { return checker, true }
	heartbeatSvc := services.NewHeartbeatService(heartbeats, newMockBus())
	check := scheduledCheck{Monitor: queued, CheckConfig: checkConfigForMonitor(queued)}

	switch mode {
	case "local":
		sched := NewLocalScheduler(repo, heartbeats, checkerFn, heartbeatSvc, nil, slog.New(slog.DiscardHandler))
		sched.SetAccessService(access)
		sched.runCheck(context.Background(), check)
	case "sharded":
		sched := NewShardedScheduler(repo, checkerFn, heartbeatSvc, nil, slog.New(slog.DiscardHandler), ShardedSchedulerConfig{})
		sched.SetAccessService(access)
		sched.runCheck(context.Background(), check)
	default:
		t.Fatalf("unknown scheduler mode %q", mode)
	}
	return checker.calls
}

// Both hub schedulers must resolve the live owner immediately before invoking
// a checker. The queued monitor intentionally retains the demoted owner after
// the repository row is reassigned, proving stale snapshots cannot decide.
func TestSchedulersRequireCurrentAdminForPrivilegedExecution(t *testing.T) {
	ctx := context.Background()
	users := memory.NewUserRepo()
	demoted := &domain.User{Username: "demoted", Active: true, IsAdmin: true}
	admin := &domain.User{Username: "replacement-admin", Active: true, IsAdmin: true}
	for _, user := range []*domain.User{demoted, admin} {
		if err := users.Create(ctx, user); err != nil {
			t.Fatal(err)
		}
	}
	access := services.NewAccessService(users, memory.NewUserPermissionRepo(), nil, nil)
	if allowed, err := access.CanUseMonitorType(ctx, demoted.ID, "docker"); err != nil || !allowed {
		t.Fatalf("admin before demotion may use Docker = (%v, %v); want (true, nil)", allowed, err)
	}
	demoted.IsAdmin = false
	if err := users.Update(ctx, demoted); err != nil {
		t.Fatal(err)
	}
	access.InvalidateUser(demoted.ID)

	for _, mode := range []string{"local", "sharded"} {
		for _, monitorType := range []string{"docker", "database"} {
			t.Run(mode+"/"+monitorType, func(t *testing.T) {
				queued := &domain.Monitor{ID: 1, UserID: demoted.ID, Type: monitorType, Active: true, Interval: 60, Timeout: 5}
				repo := newMockMonitorRepo(queued)

				if calls := executeScheduledCheck(t, mode, repo, access, queued); calls != 0 {
					t.Fatalf("demoted owner executed %d privileged checks; want 0", calls)
				}

				current := *queued
				current.UserID = admin.ID
				if err := repo.Update(ctx, &current); err != nil {
					t.Fatal(err)
				}
				if calls := executeScheduledCheck(t, mode, repo, access, queued); calls != 1 {
					t.Fatalf("reassigned admin owner executed %d privileged checks; want 1", calls)
				}

				if calls := executeScheduledCheck(t, mode, repo, nil, queued); calls != 0 {
					t.Fatalf("scheduler without access service executed %d privileged checks; want 0", calls)
				}
			})
		}
	}
}

// Ordinary monitor types do not gain an administrator requirement from the
// privileged driver gate, including in scheduler-focused test compositions
// that do not attach an access service.
func TestSchedulersPreserveOrdinaryMonitorExecution(t *testing.T) {
	for _, mode := range []string{"local", "sharded"} {
		t.Run(mode, func(t *testing.T) {
			monitor := &domain.Monitor{ID: 1, UserID: 7, Type: "http", Active: true, Interval: 60, Timeout: 5}
			if calls := executeScheduledCheck(t, mode, newMockMonitorRepo(monitor), nil, monitor); calls != 1 {
				t.Fatalf("ordinary monitor executed %d checks; want 1", calls)
			}
		})
	}
}
