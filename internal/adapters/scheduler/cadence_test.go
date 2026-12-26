package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// edgeCadenceStore keeps just enough source state for retry confirmation.
type edgeCadenceStore struct {
	ports.EdgeCheckRepository
	state *domain.RegionalState
	fail  error
}

func (s *edgeCadenceStore) ReadIdentity(context.Context) (domain.EdgeIdentity, error) {
	return domain.EdgeIdentity{HubID: "hub", ProbeID: "probe", StreamID: "stream", ConfigRevision: 1}, nil
}

func (s *edgeCadenceStore) AcceptConnectionGeneration(context.Context, string, int64) error {
	return errors.New("unexpected session mutation")
}

func (s *edgeCadenceStore) ReadEdgeEvidence(context.Context, int64, int64) (domain.EdgeMonitorEvidence, error) {
	return domain.EdgeMonitorEvidence{State: s.state}, nil
}

func (s *edgeCadenceStore) CommitEdgeCheck(_ context.Context, r domain.EdgeCheckRecord) (domain.RegionalObservation, error) {
	if s.fail != nil {
		return domain.RegionalObservation{}, s.fail
	}
	o := r.Observation
	s.state = &domain.RegionalState{Status: o.Status, DownCount: o.DownCount}
	return o, nil
}

// cadenceDriver records one check and returns the wait before the next one,
// rounded to whole seconds.
type cadenceDriver func(t *testing.T, result ports.CheckResult) time.Duration

// firstDue asks a hub scheduler second by second when the monitor is due.
func firstDue(t *testing.T, m *domain.Monitor, start time.Time, due func(*domain.Monitor, time.Time) bool) time.Duration {
	t.Helper()
	for wait := time.Second; wait <= 10*time.Minute; wait += time.Second {
		// Half a second absorbs the time this test itself takes.
		if due(m, start.Add(wait+500*time.Millisecond)) {
			return wait
		}
	}
	t.Fatal("the monitor is never due again")
	return 0
}

// cadenceDrivers runs the same monitor through every production scheduler.
func cadenceDrivers(monitor *domain.Monitor) map[string]cadenceDriver {
	checker := &mockChecker{}
	lookup := func(string) (ports.Checker, bool) { return checker, true }
	logger := slog.New(slog.DiscardHandler)

	local := NewLocalScheduler(newMockMonitorRepo(monitor), nil, lookup,
		services.NewHeartbeatService(newMockHeartbeatRepo(), newMockBus()), nil, logger)
	sharded := NewShardedScheduler(newMockMonitorRepo(monitor), lookup,
		services.NewHeartbeatService(newMockHeartbeatRepo(), newMockBus()), nil, logger, ShardedSchedulerConfig{WorkerID: "worker-a"})
	store := &edgeCadenceStore{}
	edge := NewEdgeScheduler(nil, services.NewEdgeRecordingService(store, store, nil), lookup, nil)
	config := &domain.EdgeResolvedConfig{Metadata: domain.ProbeConfigMetadata{
		ProbeConfigTarget: domain.ProbeConfigTarget{HubID: "hub", ProbeID: "probe"}, Revision: 1,
	}}

	return map[string]cadenceDriver{
		"local": func(t *testing.T, result ports.CheckResult) time.Duration {
			checker.result = result
			start := time.Now().UTC()
			local.lastCheck.Store(monitor.ID, start)
			local.cadence.started(monitor.ID)
			local.runCheck(t.Context(), scheduledCheck{Monitor: monitor})
			return firstDue(t, monitor, start, local.shouldRun)
		},
		"sharded": func(t *testing.T, result ports.CheckResult) time.Duration {
			checker.result = result
			start := time.Now().UTC()
			sharded.lastCheck.Store(monitor.ID, start)
			sharded.cadence.started(monitor.ID)
			sharded.runCheck(t.Context(), scheduledCheck{Monitor: monitor})
			return firstDue(t, monitor, start, sharded.shouldRun)
		},
		"edge": func(t *testing.T, result ports.CheckResult) time.Duration {
			checker.result = result
			start := time.Now().UTC()
			done := edge.execute(t.Context(), config, domain.EdgeResolvedAssignment{Monitor: monitor, Generation: 1})
			if done.err != nil {
				t.Fatal(done.err)
			}
			return done.next.Sub(start).Round(time.Second)
		},
	}
}

// Hub and remote probe schedulers must confirm a failure at the same pace
// (GitHub #378): retry_interval while PENDING, interval once UP or DOWN.
func TestSchedulersShareRetryCadence(t *testing.T) {
	up := ports.CheckResult{Status: domain.StatusUp}
	down := ports.CheckResult{Status: domain.StatusDown}
	limited := ports.CheckResult{Status: domain.StatusDown, RateLimit: &ports.RateLimit{RetryAfter: 90 * time.Second}}
	type step struct {
		result ports.CheckResult
		want   time.Duration
	}
	for _, tc := range []struct {
		name            string
		interval, retry int
		steps           []step
	}{
		{"fast retry until confirmed", 60, 20, []step{
			{up, time.Minute}, {down, 20 * time.Second}, {down, 20 * time.Second}, {down, time.Minute}, {down, time.Minute}, {up, time.Minute},
		}},
		{"recovery inside the retry window", 60, 20, []step{{down, 20 * time.Second}, {up, time.Minute}}},
		{"slow retry", 20, 50, []step{{down, 50 * time.Second}, {down, 50 * time.Second}, {down, 20 * time.Second}}},
		{"no retry interval", 60, 0, []step{{down, time.Minute}, {down, time.Minute}}},
		{"rate limited", 60, 20, []step{{limited, 90 * time.Second}, {down, 20 * time.Second}, {limited, 90 * time.Second}, {up, time.Minute}}},
	} {
		for name := range cadenceDrivers(&domain.Monitor{}) {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				monitor := &domain.Monitor{ID: 7, Type: "http", Active: true, Interval: tc.interval, RetryInterval: tc.retry, MaxRetries: 2, Timeout: 5}
				check := cadenceDrivers(monitor)[name]
				for i, step := range tc.steps {
					if got := check(t, step.result); got != step.want {
						t.Fatalf("check %d: next check after %s, want %s", i+1, got, step.want)
					}
				}
			})
		}
	}
}

// While a check runs, only the plain interval counts: a retry must not start
// beside the slow check it is meant to repeat.
func TestCheckCadenceRetryNeverOverlapsRunningCheck(t *testing.T) {
	monitor := &domain.Monitor{ID: 7, Active: true, Interval: 60, RetryInterval: 5}
	sched := NewLocalScheduler(newMockMonitorRepo(monitor), nil, nil, nil, nil, slog.New(slog.DiscardHandler))
	start := time.Now().UTC()
	sched.cadence.recorded(monitor.ID, domain.StatusPending, nil, start.Add(-10*time.Second))
	sched.lastCheck.Store(monitor.ID, start.Add(-15*time.Second))
	if !sched.shouldRun(monitor, start) {
		t.Fatal("the retry is due")
	}
	sched.lastCheck.Store(monitor.ID, start)
	sched.cadence.started(monitor.ID)
	if sched.shouldRun(monitor, start.Add(30*time.Second)) {
		t.Fatal("a second retry started while the first was still running")
	}
}

// An edited monitor must not wait out a backoff computed from its old interval.
func TestCheckCadenceFollowsEditedInterval(t *testing.T) {
	monitor := &domain.Monitor{ID: 7, Active: true, Interval: 3600}
	sched := NewLocalScheduler(newMockMonitorRepo(monitor), nil, nil, nil, nil, slog.New(slog.DiscardHandler))
	start := time.Now().UTC()
	sched.lastCheck.Store(monitor.ID, start)
	sched.cadence.recorded(monitor.ID, domain.StatusDown, &ports.RateLimit{RetryAfter: 24 * time.Hour}, start)
	if sched.shouldRun(monitor, start.Add(90*time.Minute)) {
		t.Fatal("the backoff was ignored")
	}
	edited := *monitor
	edited.Interval = 60
	if !sched.shouldRun(&edited, start.Add(3*time.Minute)) {
		t.Fatal("the edited interval was ignored")
	}
}

// refusingSettings refuses every check result.
type refusingSettings struct {
	ports.LocalHeartbeatRecorder
	err error
}

func (refusingSettings) GetState(context.Context, int64, string) (*domain.RegionalState, error) {
	return nil, ports.ErrNotFound
}

func (r refusingSettings) ReadLocalCheck(context.Context, int64, int64, int64) (*domain.LocalCheckSettings, error) {
	return nil, r.err
}

type hourlyMaintenance struct {
	ports.MaintenanceWindowMonitorRepository
}

func (hourlyMaintenance) ListByMonitor(context.Context, int64) ([]*domain.MaintenanceWindow, error) {
	now := time.Now().UTC()
	return []*domain.MaintenanceWindow{{Active: true, Strategy: "single", StartDate: now.Add(-time.Hour), EndDate: now.Add(time.Hour)}}, nil
}

// When a monitor gets another address during its check, the result is thrown away. The new
// address must not wait for the rest of the interval.
func TestMonitorIsDueAtOnceAfterItsSettingsChanged(t *testing.T) {
	for _, tc := range []struct {
		name, kind  string
		maintenance *services.MaintenanceService
	}{
		{"check", "http", nil},
		{"maintenance", "http", services.NewMaintenanceService(nil, hourlyMaintenance{}, nil)},
		{"missed push", "push", nil},
	} {
		for _, failure := range []struct {
			err    error
			atOnce bool
		}{{ports.ErrSettingsChanged, true}, {errors.New("disk I/O error"), false}} {
			monitor := &domain.Monitor{ID: 7, Type: tc.kind, Active: true, Interval: 60, Timeout: 5}
			settings := refusingSettings{err: failure.err}
			heartbeats := services.NewHeartbeatService(newMockHeartbeatRepo(), newMockBus())
			heartbeats.SetRegionalRecorder(nil, settings)
			heartbeats.SetCheckSettings(settings)
			lookup := func(string) (ports.Checker, bool) {
				return &mockChecker{result: ports.CheckResult{Status: domain.StatusUp}}, true
			}
			logger := slog.New(slog.DiscardHandler)
			local := NewLocalScheduler(newMockMonitorRepo(monitor), nil, lookup, heartbeats, tc.maintenance, logger)
			sharded := NewShardedScheduler(newMockMonitorRepo(monitor), lookup, heartbeats, tc.maintenance, logger, ShardedSchedulerConfig{WorkerID: "worker-a"})
			start := time.Now().UTC()
			local.lastCheck.Store(monitor.ID, start)
			sharded.lastCheck.Store(monitor.ID, start)
			local.runCheck(t.Context(), scheduledCheck{Monitor: monitor, Generation: 1, ConfigRevision: 3})
			sharded.runCheck(t.Context(), scheduledCheck{Monitor: monitor, Generation: 1, ConfigRevision: 3})
			for name, due := range map[string]bool{"local": local.shouldRun(monitor, start.Add(time.Second)), "sharded": sharded.shouldRun(monitor, start.Add(time.Second))} {
				if due != failure.atOnce {
					t.Errorf("%s/%s after %q: due at once = %v, want %v", tc.name, name, failure.err, due, failure.atOnce)
				}
			}
		}
	}
}

// appliedSettingsFunc answers like a hub whose settings are saved and applied.
type appliedSettingsFunc func() (*domain.LocalProbeConfigDefinition, error)

func (f appliedSettingsFunc) ReadAppliedLocal(context.Context) (*domain.LocalProbeConfigDefinition, error) {
	return f()
}

// Saves can hit every tick. Checks still start if the settings are applied before the next
// one.
func TestTickWaitsForSavedSettings(t *testing.T) {
	for _, tc := range []struct {
		applied time.Duration
		err     error
	}{{0, nil}, {300 * time.Millisecond, nil}, {time.Hour, ports.ErrSettingsNotApplied}} {
		synctest.Test(t, func(t *testing.T) {
			start, reads := time.Now(), 0
			applied, err := readAppliedSettings(t.Context(), appliedSettingsFunc(func() (*domain.LocalProbeConfigDefinition, error) {
				reads++
				if time.Since(start) < tc.applied {
					return nil, ports.ErrSettingsNotApplied
				}
				return &domain.LocalProbeConfigDefinition{Revision: 2}, nil
			}))
			if !errors.Is(err, tc.err) || (applied != nil) != (tc.err == nil) || time.Since(start) >= time.Second || reads > 6 {
				t.Fatalf("applied after %v: %+v, error %v after %v and %d reads", tc.applied, applied, err, time.Since(start), reads)
			}
		})
	}
	failed, reads := errors.New("no database"), 0
	if _, err := readAppliedSettings(t.Context(), appliedSettingsFunc(func() (*domain.LocalProbeConfigDefinition, error) {
		reads++
		return nil, failed
	})); !errors.Is(err, failed) || reads != 1 {
		t.Fatalf("error %v after %d reads", err, reads)
	}
}
