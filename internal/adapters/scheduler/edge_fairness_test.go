package scheduler

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// busyEdgeProbe has many monitors that all time out. Its settings are saved again every
// saveEvery, if that is set.
type busyEdgeProbe struct {
	ports.EdgeCheckRepository
	monitors  []domain.EdgeResolvedAssignment
	started   time.Time
	saveEvery time.Duration

	mu      sync.Mutex
	checks  map[int64]int
	running int
	most    int
}

func (p *busyEdgeProbe) revision() int64 {
	if p.saveEvery == 0 {
		return 1
	}
	return 1 + int64(time.Since(p.started)/p.saveEvery)
}

func (p *busyEdgeProbe) Load(context.Context) (*domain.EdgeResolvedConfig, error) {
	return &domain.EdgeResolvedConfig{Assignments: p.monitors, Metadata: domain.ProbeConfigMetadata{
		ProbeConfigTarget: domain.ProbeConfigTarget{HubID: "hub", ProbeID: "probe"}, Revision: p.revision(),
	}}, nil
}

func (p *busyEdgeProbe) ReadIdentity(context.Context) (domain.EdgeIdentity, error) {
	return domain.EdgeIdentity{HubID: "hub", ProbeID: "probe", StreamID: "stream", ConfigRevision: p.revision()}, nil
}

func (*busyEdgeProbe) AcceptConnectionGeneration(context.Context, string, int64) error {
	return errors.New("unexpected session mutation")
}

func (*busyEdgeProbe) ReadEdgeEvidence(context.Context, int64, int64) (domain.EdgeMonitorEvidence, error) {
	return domain.EdgeMonitorEvidence{}, nil
}

func (*busyEdgeProbe) CommitEdgeCheck(_ context.Context, r domain.EdgeCheckRecord) (domain.RegionalObservation, error) {
	return r.Observation, nil
}

func (*busyEdgeProbe) Type() string                  { return "http" }
func (*busyEdgeProbe) Validate(map[string]any) error { return nil }
func (p *busyEdgeProbe) Check(ctx context.Context, config map[string]any) (ports.CheckResult, error) {
	p.mu.Lock()
	p.checks[config["id"].(int64)]++
	p.running++
	p.most = max(p.most, p.running)
	p.mu.Unlock()
	<-ctx.Done()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running--
	return ports.CheckResult{Status: domain.StatusDown}, nil
}

// With 200 monitors that time out after 30 seconds, one round takes more than three minutes.
// The first monitors are due again long before, but the others were due first.
func TestEdgeScheduler_ReachesEveryMonitorWhenChecksTimeOut(t *testing.T) {
	for _, tc := range []struct {
		name      string
		saveEvery time.Duration
	}{
		{name: "same settings"},
		{name: "settings are saved often", saveEvery: 20 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &busyEdgeProbe{started: time.Now(), saveEvery: tc.saveEvery, checks: map[int64]int{}}
				for id := range int64(200) {
					p.monitors = append(p.monitors, domain.EdgeResolvedAssignment{Generation: 1, Monitor: &domain.Monitor{
						ID: id + 1, Type: "http", Active: true, Interval: 60, Timeout: 30, Config: map[string]any{"id": id + 1},
					}})
				}
				s := NewEdgeScheduler(p, services.NewEdgeRecordingService(p, p, nil), func(string) (ports.Checker, bool) { return p, true }, nil)
				ctx, cancel := context.WithCancel(t.Context())
				stopped := make(chan error, 1)
				go func() { stopped <- s.Run(ctx, func(err error) { t.Error(err) }) }()
				time.Sleep(4 * time.Minute)
				cancel()
				_ = <-stopped

				never, most := 0, 0
				for _, a := range p.monitors {
					n := p.checks[a.Monitor.ID]
					if n == 0 {
						never++
					}
					most = max(most, n)
				}
				if never > 0 {
					t.Errorf("%d of 200 monitors were never checked", never)
				}
				if most > 2 {
					t.Errorf("one monitor was checked %d times in the first two rounds", most)
				}
				if p.most != 32 {
					t.Errorf("%d checks ran at the same time, want 32", p.most)
				}
			})
		})
	}
}
