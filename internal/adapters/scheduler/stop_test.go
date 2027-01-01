package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// hangingChecker checks a target that never answers.
type hangingChecker struct {
	mockChecker
	fails bool // with an error instead of a result
}

func (c *hangingChecker) Check(ctx context.Context, _ map[string]any) (ports.CheckResult, error) {
	<-ctx.Done()
	if c.fails {
		return ports.CheckResult{}, ctx.Err()
	}
	return ports.CheckResult{Status: domain.StatusDown, Message: ctx.Err().Error()}, nil
}

// A check that the scheduler itself cut off says nothing about the monitor. One that ran
// into its own time limit does.
func TestStoppedSchedulerRecordsNoCheckThatItCutOff(t *testing.T) {
	type run func(context.Context, *domain.Monitor)
	schedulers := map[string]func(ports.Checker, *services.HeartbeatService) run{
		"local": func(checker ports.Checker, heartbeats *services.HeartbeatService) run {
			s := NewLocalScheduler(newMockMonitorRepo(), nil, func(string) (ports.Checker, bool) { return checker, true }, heartbeats, nil, slog.New(slog.DiscardHandler))
			return func(ctx context.Context, m *domain.Monitor) { s.runCheck(ctx, scheduledCheck{Monitor: m}) }
		},
		"sharded": func(checker ports.Checker, heartbeats *services.HeartbeatService) run {
			s := NewShardedScheduler(newMockMonitorRepo(), func(string) (ports.Checker, bool) { return checker, true }, heartbeats, nil, slog.New(slog.DiscardHandler), ShardedSchedulerConfig{WorkerID: "worker-a"})
			return func(ctx context.Context, m *domain.Monitor) { s.runCheck(ctx, scheduledCheck{Monitor: m}) }
		},
	}
	for name, newScheduler := range schedulers {
		for _, tc := range []struct {
			name              string
			fails, upsideDown bool
			stopAfter         time.Duration
			want              []domain.Status
		}{
			{"stopped", false, false, time.Second, nil},
			{"stopped, the checker returns an error", true, false, time.Second, nil},
			{"stopped, upside down", false, true, time.Second, nil},
			{"own time limit", false, false, time.Minute, []domain.Status{domain.StatusDown}},
			{"own time limit, the checker returns an error", true, false, time.Minute, []domain.Status{domain.StatusDown}},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					stored := newMockHeartbeatRepo()
					check := newScheduler(&hangingChecker{fails: tc.fails}, services.NewHeartbeatService(stored, newMockBus()))
					ctx, stop := context.WithCancel(t.Context())
					defer stop()
					time.AfterFunc(tc.stopAfter, stop)
					check(ctx, &domain.Monitor{ID: 1, Type: "http", Active: true, Interval: 60, Timeout: 5, UpsideDown: tc.upsideDown})
					got := make([]domain.Status, 0, 1)
					for _, hb := range stored.heartbeats {
						got = append(got, hb.Status)
					}
					if !slices.Equal(got, tc.want) {
						t.Fatalf("stored %v; want %v", got, tc.want)
					}
				})
			})
		}
	}
}

// leaseTable holds the leases of all workers like the database does.
type leaseTable struct {
	mu     sync.Mutex
	ids    []int64
	owner  map[int64]string
	leased map[int64]time.Time
	events []string
}

// leaseView is what one worker uses.
type leaseView struct {
	*mockMonitorRepo
	*leaseTable
}

func newLeaseTable(ids ...int64) *leaseTable {
	return &leaseTable{ids: ids, owner: map[int64]string{}, leased: map[int64]time.Time{}}
}

func (r *leaseTable) give(worker string, at time.Time, ids ...int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		r.owner[id], r.leased[id] = worker, at
	}
}

func (r *leaseTable) of(worker string) []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	owned := make([]int64, 0, len(r.ids))
	for _, id := range r.ids {
		if r.owner[id] == worker {
			owned = append(owned, id)
		}
	}
	return owned
}

func (r *leaseTable) note(event string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *leaseTable) noted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func (r leaseView) ClaimBatch(_ context.Context, worker string, limit int, ttl time.Duration) ([]*domain.Monitor, error) {
	r.leaseTable.mu.Lock()
	defer r.leaseTable.mu.Unlock()
	claimed := make([]*domain.Monitor, 0, len(r.ids))
	for _, id := range r.ids {
		if len(claimed) < limit && (r.owner[id] == "" || r.owner[id] == worker || time.Since(r.leased[id]) > ttl) {
			r.owner[id], r.leased[id] = worker, time.Now()
			claimed = append(claimed, &domain.Monitor{ID: id})
		}
	}
	return claimed, nil
}

func (r leaseView) RefreshLease(_ context.Context, worker string, ttl time.Duration) (int64, error) {
	r.leaseTable.mu.Lock()
	defer r.leaseTable.mu.Unlock()
	var n int64
	for _, id := range r.ids {
		if r.owner[id] == worker && time.Since(r.leased[id]) <= ttl {
			r.leased[id] = time.Now()
			n++
		}
	}
	return n, nil
}

func (r leaseView) ReleaseLeases(_ context.Context, worker string) (int64, error) {
	r.note("released")
	owned := r.of(worker)
	r.give("", time.Time{}, owned...)
	return int64(len(owned)), nil
}

func (r leaseView) ListByWorker(_ context.Context, worker string, _ time.Time) ([]*domain.LeasedMonitor, error) {
	owned := r.of(worker)
	out := make([]*domain.LeasedMonitor, 0, len(owned))
	for _, id := range owned {
		out = append(out, leased(&domain.Monitor{ID: id, Type: "http", Active: true, Interval: 3600, Timeout: 5}, worker, 1))
	}
	return out, nil
}

// slowRecorder needs some time to store a result.
type slowRecorder struct {
	fakeLocalRecorder
	table *leaseTable
	takes time.Duration
}

func (r *slowRecorder) CommitLocalHeartbeat(ctx context.Context, commit domain.LocalHeartbeatCommit) (*domain.Heartbeat, error) {
	time.Sleep(r.takes)
	r.table.note("stored")
	return r.fakeLocalRecorder.CommitLocalHeartbeat(ctx, commit)
}

func startSharded(ctx context.Context, table *leaseTable, worker string, recorder ports.LocalHeartbeatRecorder) <-chan error {
	heartbeats := services.NewHeartbeatService(newMockHeartbeatRepo(), newMockBus())
	heartbeats.SetRegionalRecorder(nil, recorder)
	s := NewShardedScheduler(leaseView{newMockMonitorRepo(), table}, func(string) (ports.Checker, bool) { return &mockChecker{}, true },
		heartbeats, nil, slog.New(slog.DiscardHandler), ShardedSchedulerConfig{WorkerID: worker, BatchSize: 2})
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	return done
}

// A result is refused once its lease is released, so the release has to come last. But
// other workers must get the monitors even if a check never ends.
func TestShardedSchedulerReleasesAfterItsChecks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		takes time.Duration
		ends  time.Duration // after the stop
		want  []string
	}{
		{"result is being stored", 4 * time.Second, 3 * time.Second, []string{"stored", "released"}},
		{"result is stuck", time.Hour, 10 * time.Second, []string{"released"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				table := newLeaseTable(1)
				ctx, stop := context.WithCancel(t.Context())
				done := startSharded(ctx, table, "worker-a", &slowRecorder{table: table, takes: tc.takes})
				time.Sleep(2 * time.Second) // The check starts after one second.
				stopped := time.Now()
				stop()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				if took := time.Since(stopped); took != tc.ends {
					t.Errorf("stopped after %v; want %v", took, tc.ends)
				}
				if events, left := table.noted(), table.of("worker-a"); !slices.Equal(events, tc.want) || len(left) != 0 {
					t.Errorf("events %v, still leased %v; want %v and none", events, left, tc.want)
				}
				time.Sleep(2 * time.Hour) // Lets the stuck one end.
			})
		})
	}
}

// Two monitors are the limit of each worker here.
func TestFullWorkersCheckMonitorsThatNobodyElseTakes(t *testing.T) {
	t.Run("a worker died", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			table := newLeaseTable(1, 2, 3, 4, 5, 6, 7)
			table.give("worker-b", time.Now(), 3, 4, 5, 6, 7)
			ctx, stop := context.WithCancel(t.Context())
			done := startSharded(ctx, table, "worker-a", &fakeLocalRecorder{})
			time.Sleep(4 * time.Minute)
			if got := table.of("worker-a"); !slices.Equal(got, []int64{1, 2}) {
				t.Errorf("worker-a has %v before the leases of worker-b end; want its own 1 and 2", got)
			}
			time.Sleep(5 * time.Minute)
			if got := table.of("worker-a"); len(got) != 7 {
				t.Errorf("worker-a has %v; want all monitors", got)
			}
			stop()
			_ = <-done
		})
	})
	t.Run("another worker has room", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			table := newLeaseTable(1, 2, 3, 4)
			table.give("worker-b", time.Now(), 3, 4)
			ctx, stop := context.WithCancel(t.Context())
			full := startSharded(ctx, table, "worker-a", &fakeLocalRecorder{})
			time.Sleep(15 * time.Second)
			room := startSharded(ctx, table, "worker-c", &fakeLocalRecorder{})
			time.Sleep(110 * time.Second)
			table.give("", time.Time{}, 3, 4) // worker-b stops.
			time.Sleep(5 * time.Minute)
			if got := table.of("worker-c"); !slices.Equal(got, []int64{3, 4}) {
				t.Errorf("worker-c has %v; want 3 and 4", got)
			}
			stop()
			_, _ = <-full, <-room
		})
	})
}
