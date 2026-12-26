package repository_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	scheduler "github.com/fiztoz/uptime-phoenix/internal/adapters/scheduler"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func (p reviewPipeline) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := p.f.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (p reviewPipeline) apply(t *testing.T) int64 {
	t.Helper()
	active, err := refreshService(t, p.f, p.f.db).Refresh(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return active.Revision
}

// A check can take longer than saving and applying settings. Its result says something
// about the monitor as long as the monitor is still checked in the same way.
func TestResultAfterASettingsChange(t *testing.T) {
	type want struct {
		err        error
		status     domain.Status
		alerts     int
		escalation int64
	}
	stored := want{status: domain.StatusDown, alerts: 1}
	const applied, notApplied = true, false
	for _, engine := range []string{"sqlite", "mariadb"} {
		for _, tc := range []struct {
			name    string
			before  func(t *testing.T, p reviewPipeline)
			change  func(t *testing.T, p reviewPipeline)
			applied bool
			want    want
		}{
			{name: "nothing changed", applied: notApplied, want: stored},
			{
				name:   "other monitor saved",
				change: func(t *testing.T, p reviewPipeline) { localMonitor(t, p.f) }, applied: applied, want: stored,
			},
			{
				name:   "other monitor saved but not applied",
				change: func(t *testing.T, p reviewPipeline) { localMonitor(t, p.f) }, applied: notApplied, want: stored,
			},
			{
				name:    "address changed",
				change:  func(t *testing.T, p reviewPipeline) { p.setURL(t, "https://other.example.com") },
				applied: applied, want: want{err: ports.ErrSettingsChanged},
			},
			{
				name:    "address changed but not applied",
				change:  func(t *testing.T, p reviewPipeline) { p.setURL(t, "https://other.example.com") },
				applied: notApplied, want: stored,
			},
			{
				name: "address changed and changed back",
				change: func(t *testing.T, p reviewPipeline) {
					p.setURL(t, "https://other.example.com")
					p.apply(t)
					p.setURL(t, "https://example.com")
				},
				applied: applied, want: stored,
			},
			{
				name:    "timeout changed",
				change:  func(t *testing.T, p reviewPipeline) { p.set(t, "timeout = 7") },
				applied: applied, want: want{err: ports.ErrSettingsChanged},
			},
			{
				name:    "interval changed",
				change:  func(t *testing.T, p reviewPipeline) { p.set(t, "check_interval = 7") },
				applied: applied, want: stored,
			},
			{
				name: "proxy password changed",
				before: func(t *testing.T, p reviewPipeline) {
					p.exec(t, "INSERT INTO proxies (id, user_id, protocol, host, port, auth, username, password, active) SELECT 5, user_id, 'http', 'proxy.example.com', 8080, TRUE, 'phoenix', 'old', TRUE FROM monitors WHERE id = ?", p.monitor.ID)
					p.set(t, "proxy_id = 5")
				},
				change:  func(t *testing.T, p reviewPipeline) { p.exec(t, "UPDATE proxies SET password = 'new' WHERE id = 5") },
				applied: applied, want: want{err: ports.ErrSettingsChanged},
			},
			{
				name: "more retries",
				change: func(t *testing.T, p reviewPipeline) {
					p.set(t, "max_retries = 2")
				},
				applied: applied, want: want{status: domain.StatusPending},
			},
			{
				name:    "paused",
				change:  func(t *testing.T, p reviewPipeline) { p.set(t, "active = FALSE") },
				applied: applied, want: want{err: ports.ErrSettingsChanged},
			},
			{
				name:    "channel turned off",
				change:  func(t *testing.T, p reviewPipeline) { p.exec(t, "UPDATE notifications SET active = FALSE") },
				applied: applied, want: want{status: domain.StatusDown},
			},
			{
				name:    "channel deleted but not applied",
				change:  func(t *testing.T, p reviewPipeline) { p.exec(t, "DELETE FROM notifications") },
				applied: notApplied, want: stored,
			},
			{
				name:    "escalation policy assigned",
				change:  func(t *testing.T, p reviewPipeline) { p.assignPolicy(t) },
				applied: applied, want: want{status: domain.StatusDown, alerts: 1, escalation: 1},
			},
			{
				name:    "escalation policy turned off",
				before:  func(t *testing.T, p reviewPipeline) { p.assignPolicy(t) },
				change:  func(t *testing.T, p reviewPipeline) { p.exec(t, "UPDATE escalation_policies SET enabled = FALSE") },
				applied: applied, want: stored,
			},
			{
				name:    "escalation policy deleted but not applied",
				before:  func(t *testing.T, p reviewPipeline) { p.assignPolicy(t) },
				change:  func(t *testing.T, p reviewPipeline) { p.exec(t, "DELETE FROM escalation_policies") },
				applied: notApplied, want: stored,
			},
			{
				name:    "remote probe added",
				change:  func(t *testing.T, p reviewPipeline) { p.assign(t, domain.LocalProbeID, probeRegistryID1) },
				applied: applied, want: stored,
			},
			{
				name:    "moved to a remote probe",
				change:  func(t *testing.T, p reviewPipeline) { p.assign(t, probeRegistryID1) },
				applied: applied, want: want{err: ports.ErrNotFound},
			},
			{
				name: "moved to a remote probe and back",
				change: func(t *testing.T, p reviewPipeline) {
					p.assign(t, probeRegistryID1)
					p.assign(t, domain.LocalProbeID)
				},
				applied: applied, want: want{err: ports.ErrSettingsChanged},
			},
		} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				p := newReviewPipeline(t, engine, true)
				if tc.before != nil {
					tc.before(t, p)
				}
				revision := p.apply(t)
				check := ports.CheckResult{Status: domain.StatusDown, Message: "timed out", AssignmentGeneration: 1, ConfigRevision: revision}
				if tc.change != nil {
					tc.change(t, p)
				}
				if tc.applied {
					revision = p.apply(t)
				}
				status, err := p.heartbeats.RecordCheck(t.Context(), p.monitor, check)
				var results, alerts, escalations, under int64
				count := func(value *int64, query string, args ...any) {
					t.Helper()
					if err := p.f.db.NewRaw(query, args...).Scan(t.Context(), value); err != nil {
						t.Fatal(err)
					}
				}
				count(&results, "SELECT COUNT(*) FROM heartbeats")
				count(&alerts, "SELECT COUNT(*) FROM probe_delivery_intents")
				count(&escalations, "SELECT COUNT(*) FROM alert_escalations")
				count(&under, "SELECT COALESCE(MAX(config_revision), 0) FROM heartbeats")
				if tc.want.err != nil {
					if !errors.Is(err, tc.want.err) || results != 0 || alerts != 0 || escalations != 0 {
						t.Fatalf("error = %v, want %v; stored %d results, %d alerts and %d escalations", err, tc.want.err, results, alerts, escalations)
					}
					return
				}
				if err != nil || status != tc.want.status || results != 1 || under != revision || alerts != int64(tc.want.alerts) || escalations != tc.want.escalation {
					t.Fatalf("status %v, error %v, %d results under revision %d of %d, %d alerts, %d escalations; want %+v", status, err, results, under, revision, alerts, escalations, tc.want)
				}
			})
		}
	}
}

func (p reviewPipeline) set(t *testing.T, change string) {
	t.Helper()
	p.exec(t, "UPDATE monitors SET "+change+" WHERE id = ?", p.monitor.ID)
}

func (p reviewPipeline) setURL(t *testing.T, url string) {
	t.Helper()
	p.exec(t, "UPDATE monitors SET config = ? WHERE id = ?", `{"url":"`+url+`"}`, p.monitor.ID)
}

func (p reviewPipeline) assignPolicy(t *testing.T) {
	t.Helper()
	policy := &domain.EscalationPolicy{UserID: p.monitor.UserID, Name: "on call", Enabled: true, Steps: []domain.EscalationStep{{StepOrder: 1, WaitMinutes: 5, NotificationIDs: []int64{p.channel(t)}}}}
	if err := p.repos.EscalationPolicyRepo.Create(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	if err := p.repos.EscalationAssignmentRepo.AssignMonitor(t.Context(), p.monitor.ID, policy.ID); err != nil {
		t.Fatal(err)
	}
}

func (p reviewPipeline) channel(t *testing.T) int64 {
	t.Helper()
	var id int64
	if err := p.f.db.NewRaw("SELECT MIN(id) FROM notifications").Scan(t.Context(), &id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (p reviewPipeline) assign(t *testing.T, probes ...string) {
	t.Helper()
	if _, err := p.f.registry.GetByID(t.Context(), probeRegistryID1); errors.Is(err, ports.ErrNotFound) {
		p.f.remote(t, probeRegistryID1, "asia-bangkok")
	}
	set, err := p.f.assignments.GetByMonitorID(t.Context(), p.monitor.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.f.assignments.Replace(t.Context(), p.monitor.ID, set.Revision, probes, domain.HealthPolicyAnyDown); err != nil {
		t.Fatal(err)
	}
}

// Applying saved settings takes moments. A result that needs them waits.
func TestResultWaitsForSavedSettings(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		for _, tc := range []struct {
			name   string
			pushed bool // A push does not come from a check, so it has no revision.
			before func(t *testing.T, p reviewPipeline)
			change func(t *testing.T, p reviewPipeline)
		}{
			{
				name:   "another probe added",
				change: func(t *testing.T, p reviewPipeline) { p.assign(t, domain.LocalProbeID, probeRegistryID1) },
			},
			{
				name: "push after the monitor was turned on", pushed: true,
				before: func(t *testing.T, p reviewPipeline) { p.set(t, "active = FALSE") },
				change: func(t *testing.T, p reviewPipeline) { p.set(t, "active = TRUE") },
			},
		} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				p := newReviewPipeline(t, engine, true)
				if tc.before != nil {
					tc.before(t, p)
				}
				result := ports.CheckResult{Status: domain.StatusDown, AssignmentGeneration: 1, ConfigRevision: p.apply(t)}
				if tc.pushed {
					result.ConfigRevision = 0
				}
				tc.change(t, p)
				done := make(chan error, 1)
				go func() { done <- p.heartbeats.Record(t.Context(), p.monitor, result) }()
				select {
				case err := <-done:
					t.Fatalf("the result did not wait: %v", err)
				case <-time.After(300 * time.Millisecond):
				}
				p.apply(t)
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the result still waits after the settings were applied")
				}
			})
		}
	}
}

// lateSettings saves and applies settings right after a result has read the old ones.
type lateSettings struct {
	ports.LocalCheckSettingsReader
	save func()
}

func (r *lateSettings) ReadLocalCheck(ctx context.Context, monitorID, generation, revision int64) (*domain.LocalCheckSettings, error) {
	settings, err := r.LocalCheckSettingsReader.ReadLocalCheck(ctx, monitorID, generation, revision)
	r.save()
	return settings, err
}

// The transaction of a result must not use settings that are outdated by then.
func TestResultReadsItsSettingsAgain(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			p := newReviewPipeline(t, engine, true)
			result := ports.CheckResult{Status: domain.StatusDown, AssignmentGeneration: 1, ConfigRevision: p.apply(t)}
			var newest, under int64
			p.heartbeats.SetCheckSettings(&lateSettings{checkSettings(t, p.f.db), sync.OnceFunc(func() {
				p.set(t, "max_retries = 2")
				newest = p.apply(t)
			})})
			status, err := p.heartbeats.RecordCheck(t.Context(), p.monitor, result)
			if err != nil || status != domain.StatusPending {
				t.Fatalf("status %v, error %v", status, err)
			}
			if err := p.f.db.NewRaw("SELECT config_revision FROM heartbeats").Scan(t.Context(), &under); err != nil || under != newest {
				t.Fatalf("stored under revision %d, want %d: %v", under, newest, err)
			}
		})
	}
}

type slowChecker struct {
	takes    time.Duration
	enough   atomic.Bool // Checks that start from now on only end with their time limit.
	finished atomic.Int64
}

func (c *slowChecker) Type() string                  { return "http" }
func (c *slowChecker) Validate(map[string]any) error { return nil }
func (c *slowChecker) Check(ctx context.Context, _ map[string]any) (ports.CheckResult, error) {
	done := time.After(c.takes)
	if c.enough.Load() {
		done = nil
	}
	select {
	case <-ctx.Done():
	case <-done:
	}
	if !errors.Is(ctx.Err(), context.Canceled) { // The scheduler was not stopped.
		c.finished.Add(1)
	}
	return ports.CheckResult{Status: domain.StatusDown, Message: "timed out"}, nil
}

// Every check of this hub takes longer than the time between two saves.
func TestSlowChecksAreStoredWhileSettingsChange(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		for _, sharded := range []bool{false, true} {
			name := engine + "/one worker"
			if sharded {
				name = engine + "/leases"
			}
			t.Run(name, func(t *testing.T) {
				p := newReviewPipeline(t, engine, true)
				p.set(t, "check_interval = 1, timeout = 5")
				p.apply(t)
				checker := &slowChecker{takes: 1200 * time.Millisecond}
				lookup := func(string) (ports.Checker, bool) { return checker, true }
				logger := slog.New(slog.DiscardHandler)
				var run func(context.Context) error
				if sharded {
					var leases ports.MonitorRepository = mariadb.NewRepository(p.f.db).MonitorRepo
					if engine == "sqlite" {
						leases = sqlite.NewRepository(p.f.db).MonitorRepo
					}
					s := scheduler.NewShardedScheduler(leases, lookup, p.heartbeats, nil, logger, scheduler.ShardedSchedulerConfig{WorkerID: "worker-1", BatchSize: 10, LeaseTTL: time.Minute, PollEvery: time.Second})
					s.SetAssignmentRepo(p.f.assignments)
					s.SetActivationRepo(p.active)
					run = s.Run
				} else {
					s := scheduler.NewLocalScheduler(p.repos.MonitorRepo, p.repos.HeartbeatRepo, lookup, p.heartbeats, nil, logger)
					s.SetAssignmentRepo(p.f.assignments)
					s.SetActivationRepo(p.active)
					run = s.Run
				}
				ctx, stop := context.WithCancel(t.Context())
				stopped := make(chan struct{})
				go func() { defer close(stopped); _ = run(ctx) }()
				defer func() { stop(); <-stopped }()
				other := localMonitor(t, p.f)
				saves := 0
				for start := time.Now(); time.Since(start) < 6*time.Second; {
					saves++
					p.exec(t, "UPDATE monitors SET description = ? WHERE id = ?", saves, other)
					time.Sleep(50 * time.Millisecond)
					p.apply(t)
					time.Sleep(400 * time.Millisecond)
				}
				checker.enough.Store(true)
				time.Sleep(checker.takes) // The last check finishes.
				count := func(table string) (n int64) {
					t.Helper()
					if err := p.f.db.NewRaw("SELECT COUNT(*) FROM ?", bun.Ident(table)).Scan(t.Context(), &n); err != nil {
						t.Fatal(err)
					}
					return n
				}
				finished, results := checker.finished.Load(), count("heartbeats")
				for wait := time.Now(); results != finished && time.Since(wait) < 10*time.Second; finished, results = checker.finished.Load(), count("heartbeats") {
					time.Sleep(100 * time.Millisecond)
				}
				alerts := count("probe_delivery_intents")
				t.Logf("%d saves, %d checks, %d results, %d alerts", saves, finished, results, alerts)
				if finished == 0 || results != finished || alerts != 1 {
					t.Fatalf("%d of %d results were stored with %d alerts; want all of them and 1 alert", results, finished, alerts)
				}
			})
		}
	}
}

// Whoever stores a result has to know whether waiting for the settings can help.
func TestReadLocalCheckTellsWhetherToWait(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			for _, tc := range []struct {
				name                          string
				applied                       bool
				monitor, generation, revision int64 // The monitor counts from the one that is there.
				want                          error
			}{
				{"push", true, 0, 1, 0, nil},
				{"check", true, 0, 1, 1, nil},
				{"push to a hub that has just started", false, 0, 1, 0, ports.ErrSettingsNotApplied},
				{"push for a new monitor", true, 1, 1, 0, ports.ErrSettingsNotApplied},
				{"check of a monitor that is gone", true, 1, 1, 1, ports.ErrSettingsChanged},
				{"push after the monitor came back to the hub", true, 0, 2, 0, ports.ErrSettingsNotApplied},
				{"check from before that", true, 0, 2, 1, ports.ErrSettingsChanged},
			} {
				t.Run(tc.name, func(t *testing.T) {
					p := newReviewPipeline(t, engine, tc.applied)
					settings, err := checkSettings(t, p.f.db).ReadLocalCheck(t.Context(), p.monitor.ID+tc.monitor, tc.generation, tc.revision)
					if !errors.Is(err, tc.want) || (settings != nil) != (tc.want == nil) {
						t.Fatalf("settings %+v, error %v, want %v", settings, err, tc.want)
					}
				})
			}
		})
	}
}
