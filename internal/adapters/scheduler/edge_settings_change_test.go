package scheduler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/notifier"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/edge"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// edgeSettingsProbe is a real probe with one monitor. Tests save new settings for it.
type edgeSettingsProbe struct {
	store    *edge.Store
	configs  *services.EdgeConfigService
	settings probe.ConfigSnapshot
}

func newEdgeSettingsProbe(t *testing.T) *edgeSettingsProbe {
	t.Helper()
	data, err := os.ReadFile("../probe/testdata/v1/valid/config-snapshot-http.json")
	if err != nil {
		t.Fatal(err)
	}
	settings, err := probe.DecodeConfigSnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	settings.Watchdog.Enabled = false
	settings.MaintenanceWindows[0].Active = false
	m := &settings.Assignments[0].Monitor
	m.CertExpiryNotify, m.MaxRetries, m.ResendInterval, m.Interval, m.Timeout = false, 0, 0, 20, 17
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	identity := domain.EdgeIdentity{ProbeID: settings.ProbeID, StreamID: uuid.NewString(), Fingerprint: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	store, err := edge.Open(t.Context(), dir, identity, edge.WithTelemetryEncoder(probe.EdgeTelemetryEncoder{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	enrollment, at := services.NewEdgeEnrollmentService(store), time.Now().UTC()
	token, err := enrollment.Issue(t.Context(), at)
	if err != nil {
		t.Fatal(err)
	}
	runtimeToken := "phx_probe_" + base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	if err := enrollment.Accept(t.Context(), token, runtimeToken, domain.EdgeEnrollment{HubID: settings.HubID, ProbeID: identity.ProbeID, EnrollmentID: uuid.NewString(), CredentialVersion: 1}, at); err != nil {
		t.Fatal(err)
	}
	if err := store.AcceptConnectionGeneration(t.Context(), settings.HubID, 1); err != nil {
		t.Fatal(err)
	}
	protector, err := auth.NewProbeConfigProtector(bytes.Repeat([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	p := &edgeSettingsProbe{store: store, settings: settings,
		configs: services.NewEdgeConfigService(store, store, probe.NewEdgeConfigDecoder(checker.Get, notifier.Get), protector)}
	p.save(t, func(*probe.ConfigSnapshot) {})
	return p
}

// save applies new settings on the probe, as after a save on the hub.
func (p *edgeSettingsProbe) save(t *testing.T, change func(*probe.ConfigSnapshot)) {
	t.Helper()
	change(&p.settings)
	s := &p.settings
	s.Revision++
	s.NotificationChannels[0].Version, s.NotificationTemplates[0].Version = s.Revision, s.Revision
	s.ProxyBindings[0].Version, s.EscalationPolicies[0].Version = s.Revision, s.Revision
	document, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.configs.Apply(t.Context(), document, 1, time.Now().UTC()); err != nil {
		t.Fatalf("apply revision %d: %v", s.Revision, err)
	}
}

func (p *edgeSettingsProbe) scheduler(check func(context.Context, map[string]any) domain.Status) *EdgeScheduler {
	return NewEdgeScheduler(p.configs, services.NewEdgeRecordingService(p.store, p.store, CronEvaluator{}),
		func(string) (ports.Checker, bool) { return edgeCheckFunc(check), true }, CronEvaluator{})
}

func (p *edgeSettingsProbe) stored(t *testing.T) domain.EdgeMonitorEvidence {
	t.Helper()
	evidence, err := p.store.ReadEdgeEvidence(t.Context(), 42, int64(p.settings.Assignments[0].Generation))
	if err != nil {
		t.Fatal(err)
	}
	return evidence
}

type edgeCheckFunc func(context.Context, map[string]any) domain.Status

func (edgeCheckFunc) Type() string                  { return "http" }
func (edgeCheckFunc) Validate(map[string]any) error { return nil }
func (f edgeCheckFunc) Check(ctx context.Context, settings map[string]any) (ports.CheckResult, error) {
	return ports.CheckResult{Status: f(ctx, settings)}, nil
}

func setEdgeURL(url string) func(*probe.ConfigSnapshot) {
	return func(s *probe.ConfigSnapshot) {
		s.Assignments[0].Monitor.Config = json.RawMessage(`{"url":"` + url + `"}`)
	}
}

func startEdgeMaintenance(s *probe.ConfigSnapshot) {
	w := &s.MaintenanceWindows[0]
	start, end := probe.Timestamp(time.Now().UTC().Add(-time.Hour)), probe.Timestamp(time.Now().UTC().Add(time.Hour))
	w.Active, w.Strategy, w.CronExpr, w.Duration, w.StartDate, w.EndDate = true, "single", "", 0, &start, &end
}

// New settings can reach a probe during a check. Its result says something about the
// monitor as long as the monitor is still checked in the same way.
func TestEdgeResultAfterASettingsChange(t *testing.T) {
	const refused = domain.StatusUnknown
	for _, tc := range []struct {
		name    string
		changes []func(*probe.ConfigSnapshot)
		want    domain.Status
		alert   bool
		next    time.Duration
	}{
		{"nothing changed", nil, domain.StatusDown, true, 20 * time.Second},
		{"name changed", []func(*probe.ConfigSnapshot){func(s *probe.ConfigSnapshot) { s.Assignments[0].Monitor.Name = "new" }}, domain.StatusDown, true, 20 * time.Second},
		{"interval changed", []func(*probe.ConfigSnapshot){func(s *probe.ConfigSnapshot) { s.Assignments[0].Monitor.Interval = 50 }}, domain.StatusDown, true, 50 * time.Second},
		{"more retries", []func(*probe.ConfigSnapshot){func(s *probe.ConfigSnapshot) {
			s.Assignments[0].Monitor.MaxRetries, s.Assignments[0].Monitor.RetryInterval = 2, 7
		}}, domain.StatusPending, false, 7 * time.Second},
		{"channel turned off", []func(*probe.ConfigSnapshot){func(s *probe.ConfigSnapshot) { s.NotificationChannels[0].Active = false }}, domain.StatusDown, false, 20 * time.Second},
		{"maintenance started", []func(*probe.ConfigSnapshot){startEdgeMaintenance}, domain.StatusMaintenance, false, 20 * time.Second},
		{"address changed", []func(*probe.ConfigSnapshot){setEdgeURL("https://other.example.test")}, refused, false, 0},
		{"address changed and changed back", []func(*probe.ConfigSnapshot){setEdgeURL("https://other.example.test"), func(s *probe.ConfigSnapshot) {
			s.Assignments[0].Monitor.Config = json.RawMessage(`{"url":"https://example.test/health","method":"GET"}`)
		}}, domain.StatusDown, true, 20 * time.Second},
		{"proxy password changed", []func(*probe.ConfigSnapshot){func(s *probe.ConfigSnapshot) { s.ProxyBindings[0].Password = "new" }}, refused, false, 0},
		{"paused", []func(*probe.ConfigSnapshot){func(s *probe.ConfigSnapshot) { s.Assignments[0].Active = false }}, refused, false, 0},
		{"assigned again", []func(*probe.ConfigSnapshot){func(s *probe.ConfigSnapshot) { s.Assignments[0].Generation++ }}, refused, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newEdgeSettingsProbe(t)
			config, err := p.configs.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			done := p.scheduler(func(context.Context, map[string]any) domain.Status {
				for _, change := range tc.changes {
					p.save(t, change)
				}
				return domain.StatusDown
			}).execute(t.Context(), config, config.Assignments[0])
			if done.revision != int64(p.settings.Revision) {
				t.Fatalf("the check knows revision %d; want %d", done.revision, p.settings.Revision)
			}
			stored := p.stored(t)
			if tc.want == refused {
				if !errors.Is(done.err, ports.ErrConflict) || stored.State != nil || stored.Incident != nil {
					t.Fatalf("error = %v, stored %+v", done.err, stored.State)
				}
				return
			}
			if done.err != nil || stored.State == nil || stored.State.Status != tc.want || stored.State.ConfigRevision != int64(p.settings.Revision) || (stored.LastEnqueuedAt != nil) != tc.alert {
				t.Fatalf("error = %v, stored %+v, alert queued at %v", done.err, stored.State, stored.LastEnqueuedAt)
			}
			if wait := time.Until(done.next); wait > tc.next || wait < tc.next-5*time.Second {
				t.Fatalf("the next check is in %v; want %v", wait, tc.next)
			}
		})
	}
}

// A check that is skipped for a maintenance window has no result. It must not count as a
// good one when the window is removed at the same moment.
func TestEdgeSkippedCheckNeedsItsMaintenanceWindow(t *testing.T) {
	p := newEdgeSettingsProbe(t)
	p.save(t, startEdgeMaintenance)
	config, err := p.configs.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	skipped := p.scheduler(func(context.Context, map[string]any) domain.Status {
		t.Error("checked during the maintenance window")
		return domain.StatusDown
	})
	p.save(t, func(s *probe.ConfigSnapshot) { s.MaintenanceWindows[0].Active = false })
	done := skipped.execute(t.Context(), config, config.Assignments[0])
	if !errors.Is(done.err, ports.ErrSettingsChanged) || done.revision != int64(p.settings.Revision) || p.stored(t).State != nil {
		t.Fatalf("error = %v under revision %d, stored %+v", done.err, done.revision, p.stored(t).State)
	}
}

// Somebody ends the maintenance just before the monitor is due, and the scheduler does not
// know that yet. The monitor must not wait for another interval.
func TestEdgeMonitorIsCheckedRightAfterItsMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newEdgeSettingsProbe(t)
		p.save(t, func(s *probe.ConfigSnapshot) {
			startEdgeMaintenance(s)
			s.Assignments[0].Monitor.Interval = 58 // The scheduler loads its settings every five seconds.
		})
		var checked atomic.Int64
		start := time.Now()
		stop := runEdgeScheduler(t, p.scheduler(func(context.Context, map[string]any) domain.Status {
			checked.CompareAndSwap(0, int64(time.Since(start)))
			return domain.StatusDown
		}))
		defer stop()
		time.Sleep(56 * time.Second)
		if state := p.stored(t).State; state == nil || state.Status != domain.StatusMaintenance || checked.Load() != 0 {
			t.Fatalf("stored %+v, checked after %v", state, time.Duration(checked.Load()))
		}
		p.save(t, func(s *probe.ConfigSnapshot) { s.MaintenanceWindows[0].Active = false })
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if at := time.Duration(checked.Load()); at < 56*time.Second || p.stored(t).State.Status != domain.StatusDown {
			t.Fatalf("checked after %v, stored %+v", at, p.stored(t).State)
		}
	})
}

// Every check of this probe takes longer than the time between two saves.
func TestEdgeSlowChecksAreStoredWhileSettingsChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newEdgeSettingsProbe(t)
		checks, running := 0, 0
		var ended time.Time
		s := p.scheduler(func(ctx context.Context, _ map[string]any) domain.Status {
			checks++
			running++
			defer func() { running-- }()
			if running > 1 {
				t.Error("the monitor is checked twice at the same time")
			}
			select {
			case <-ctx.Done():
				t.Error("a valid check was stopped")
			case <-time.After(16 * time.Second): // Less than the timeout.
			}
			ended = time.Now()
			return domain.StatusDown
		})
		ctx, stop := context.WithCancel(t.Context())
		quiesce, finished := make(chan struct{}), make(chan error, 1)
		go func() { finished <- s.RunUntilQuiesced(ctx, quiesce, func(err error) { t.Error(err) }) }()
		for range 30 {
			time.Sleep(3 * time.Second)
			p.save(t, func(s *probe.ConfigSnapshot) { s.Assignments[0].Monitor.Description += "." })
		}
		close(quiesce)
		if err := <-finished; err != nil {
			t.Error(err)
		}
		stop()
		identity, err := p.store.ReadIdentity(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// Every stored check is one event. The first one also opens the outage.
		if checks < 4 || identity.LastCreatedSeq != int64(checks)+1 {
			t.Fatalf("%d checks were stored as %d events", checks, identity.LastCreatedSeq)
		}
		if at := p.stored(t).State.ObservedAt; !at.Equal(ended) {
			t.Fatalf("the last check ended at %v and was stored for %v", ended, at)
		}
	})
}

// A check with outdated settings is stopped, and the monitor is checked again at once. A
// check that ends before that must not run over and over with the old settings.
func TestEdgeChangedMonitorIsCheckedAgainAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name         string
		takes, again time.Duration
	}{{"still running", 15 * time.Second, 5 * time.Second}, {"just ended", 2 * time.Second, 2 * time.Second}, {"not running", 10 * time.Millisecond, 5 * time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newEdgeSettingsProbe(t)
				var checked []string
				var started []time.Duration
				began := time.Now()
				s := p.scheduler(func(ctx context.Context, settings map[string]any) domain.Status {
					url, _ := settings["url"].(string)
					checked, started = append(checked, url), append(started, time.Since(began))
					select {
					case <-ctx.Done():
					case <-time.After(tc.takes):
					}
					if url == "https://new.example.test" {
						return domain.StatusUp
					}
					return domain.StatusDown
				})
				defer runEdgeScheduler(t, s)()
				time.Sleep(time.Second)
				p.save(t, setEdgeURL("https://new.example.test"))
				time.Sleep(4500*time.Millisecond + tc.takes)
				synctest.Wait()
				if len(checked) != 2 || checked[1] != "https://new.example.test" || started[1] > tc.again+250*time.Millisecond {
					t.Fatalf("checked %q after %v", checked, started)
				}
				if state := p.stored(t).State; state == nil || state.Status != domain.StatusUp || state.ConfigRevision != int64(p.settings.Revision) {
					t.Fatalf("stored %+v", state)
				}
			})
		})
	}
}

// slowEdgeConfigs takes a moment for one of its loads.
type slowEdgeConfigs struct {
	ports.EdgeConfigReader
	loads atomic.Int32
	slow  int32
}

func (c *slowEdgeConfigs) Load(ctx context.Context) (*domain.EdgeResolvedConfig, error) {
	load := c.loads.Add(1)
	config, err := c.EdgeConfigReader.Load(ctx)
	if load == c.slow {
		time.Sleep(100 * time.Millisecond)
	}
	return config, err
}

// The scheduler can already be loading the new settings when a check with the old ones ends.
func TestEdgeCheckEndsWhileSettingsAreLoaded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newEdgeSettingsProbe(t)
		p.save(t, func(s *probe.ConfigSnapshot) { s.Assignments[0].Monitor.Interval = 3600 })
		began := time.Now()
		var started []time.Duration
		s := p.scheduler(func(context.Context, map[string]any) domain.Status {
			started = append(started, time.Since(began))
			time.Sleep(5050 * time.Millisecond)
			return domain.StatusUp
		})
		configs := &slowEdgeConfigs{EdgeConfigReader: p.configs, slow: 2}
		s.configs = configs
		defer runEdgeScheduler(t, s)()
		time.Sleep(time.Second)
		p.save(t, setEdgeURL("https://new.example.test"))
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(started) != 2 || started[1] > 6*time.Second {
			t.Fatalf("checks started after %v", started)
		}
	})
}

// A failed check during a save counts, so the next one is its retry and has to wait.
func TestEdgeCheckDuringASaveIsRetriedInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newEdgeSettingsProbe(t)
		p.save(t, func(s *probe.ConfigSnapshot) {
			m := &s.Assignments[0].Monitor
			m.MaxRetries, m.RetryInterval, m.Interval = 1, 60, 120
		})
		began := time.Now()
		var started atomic.Int32
		s := p.scheduler(func(context.Context, map[string]any) domain.Status {
			started.Add(1)
			time.Sleep(2 * time.Second)
			return domain.StatusDown
		})
		defer runEdgeScheduler(t, s)()
		time.Sleep(time.Second)
		p.save(t, func(s *probe.ConfigSnapshot) { s.Assignments[0].Monitor.Description += "." })
		for _, want := range []struct {
			after  time.Duration
			checks int32
			status domain.Status
		}{{50 * time.Second, 1, domain.StatusPending}, {70 * time.Second, 2, domain.StatusDown}} {
			time.Sleep(want.after - time.Since(began))
			synctest.Wait()
			if state := p.stored(t).State; started.Load() != want.checks || state == nil || state.Status != want.status {
				t.Fatalf("after %v: %d checks started, stored %+v", want.after, started.Load(), state)
			}
		}
	})
}

// runEdgeScheduler starts s and returns what stops it.
func runEdgeScheduler(t *testing.T, s *EdgeScheduler) func() {
	ctx, stop := context.WithCancel(t.Context())
	finished := make(chan error, 1)
	go func() { finished <- s.Run(ctx, func(err error) { t.Error(err) }) }()
	return func() {
		stop()
		if err := <-finished; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}
}
