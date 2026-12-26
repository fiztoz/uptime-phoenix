package services

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// This fake implements the atomic port, including rejected stale evaluations,
// rather than letting service tests silently fall back to two separate writes.
type fakeLocalHeartbeatRecorder struct {
	*fakeRegionalRepo
	heartbeats   *fakeHeartbeatRepo
	beforeCommit func()
	commitErr    error
	attempts     []domain.LocalHeartbeatCommit
}

func (r *fakeLocalHeartbeatRecorder) CommitLocalHeartbeat(ctx context.Context, commit domain.LocalHeartbeatCommit) (*domain.Heartbeat, error) {
	r.attempts = append(r.attempts, commit)
	if r.beforeCommit != nil {
		r.beforeCommit()
	}
	if r.commitErr != nil {
		return nil, r.commitErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	hb := commit.Heartbeat
	key := regionalStateKey(hb.MonitorID, hb.ProbeID)
	if r.states[key].Seq != commit.ExpectedStateSeq {
		return nil, ports.ErrStaleLocalState
	}
	hb.SourceSeq = int64(len(r.obs)) + 1
	if err := r.heartbeats.Save(ctx, &hb); err != nil {
		return nil, err
	}
	obs := domain.RegionalObservation{
		MonitorID: hb.MonitorID, ProbeID: hb.ProbeID, AssignmentGeneration: hb.AssignmentGeneration,
		StreamID: hb.StreamID, Seq: hb.SourceSeq, Status: hb.Status, RawStatus: commit.RawStatus,
		DownCount: hb.DownCount, ObservedAt: hb.Time, ReceivedAt: hb.ReceivedAt,
	}
	r.obs = append(r.obs, obs)
	r.states[key] = domain.RegionalState{MonitorID: hb.MonitorID, ProbeID: hb.ProbeID,
		AssignmentGeneration: hb.AssignmentGeneration, StreamID: hb.StreamID, Seq: hb.SourceSeq,
		Status: hb.Status, DownCount: hb.DownCount, ObservedAt: hb.Time, ReceivedAt: hb.ReceivedAt}
	return &hb, nil
}

func TestLocalHeartbeatRetriesStaleEvaluationBeforePublishing(t *testing.T) {
	ctx := context.Background()
	heartbeats, regional, bus := newFakeHeartbeatRepo(), newFakeRegionalRepo(), newFakeBus()
	recorder := &fakeLocalHeartbeatRecorder{fakeRegionalRepo: regional, heartbeats: heartbeats}
	svc := NewHeartbeatService(heartbeats, bus)
	svc.SetRegionalRecorder(nil, recorder)
	monitor := &domain.Monitor{ID: 1, MaxRetries: 1}
	recorder.beforeCommit = func() {
		recorder.beforeCommit = nil
		// A different worker confirms the first failure after our initial read.
		regional.states[regionalStateKey(1, domain.LocalProbeID)] = domain.RegionalState{
			MonitorID: 1, ProbeID: domain.LocalProbeID, AssignmentGeneration: 1,
			Seq: 1, Status: domain.StatusPending, DownCount: 1,
		}
		regional.obs = append(regional.obs, domain.RegionalObservation{Seq: 1})
	}
	if err := svc.Record(ctx, monitor, ports.CheckResult{Status: domain.StatusDown}); err != nil {
		t.Fatal(err)
	}
	if len(heartbeats.heartbeats) != 1 || heartbeats.heartbeats[0].SourceSeq != 2 || heartbeats.heartbeats[0].DownCount != 2 || heartbeats.heartbeats[0].Status != domain.StatusDown {
		t.Fatalf("stale evaluation was persisted: %+v", heartbeats.heartbeats)
	}
	if len(bus.events) != 2 {
		t.Fatalf("retry published intermediate hints: %+v", bus.events)
	}
	if len(recorder.attempts) != 2 || !recorder.attempts[0].Heartbeat.Time.Equal(recorder.attempts[1].Heartbeat.Time) || recorder.attempts[0].RawStatus != recorder.attempts[1].RawStatus {
		t.Fatal("retry changed the original check result or time")
	}
}

func TestLocalHeartbeatRetryCannotMoveResultToNewAssignment(t *testing.T) {
	ctx := context.Background()
	heartbeats, regional, bus := newFakeHeartbeatRepo(), newFakeRegionalRepo(), newFakeBus()
	assignments := healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{
		1: {MonitorID: 1, Assignments: []domain.ProbeAssignment{{MonitorID: 1, ProbeID: domain.LocalProbeID, Generation: 1}}},
	}}
	recorder := &fakeLocalHeartbeatRecorder{fakeRegionalRepo: regional, heartbeats: heartbeats, commitErr: ports.ErrStaleLocalState}
	recorder.beforeCommit = func() {
		assignments.sets[1].Assignments[0].Generation = 2
	}
	svc := NewHeartbeatService(heartbeats, bus)
	svc.SetRegionalRecorder(assignments, recorder)
	if err := svc.Record(ctx, &domain.Monitor{ID: 1}, ports.CheckResult{Status: domain.StatusDown}); !errors.Is(err, ports.ErrSettingsChanged) {
		t.Fatalf("result was retargeted after assignment replacement: %v", err)
	}
	if len(recorder.attempts) != 1 || len(heartbeats.heartbeats) != 0 || len(bus.events) != 0 {
		t.Fatal("assignment replacement produced a retried write or hint")
	}
}

func TestLocalHeartbeatCommitFailurePublishesNothing(t *testing.T) {
	ctx := context.Background()
	heartbeats, regional, bus := newFakeHeartbeatRepo(), newFakeRegionalRepo(), newFakeBus()
	failure := errors.New("disk full")
	recorder := &fakeLocalHeartbeatRecorder{fakeRegionalRepo: regional, heartbeats: heartbeats, commitErr: failure}
	svc := NewHeartbeatService(heartbeats, bus)
	svc.SetRegionalRecorder(nil, recorder)
	if err := svc.Record(ctx, &domain.Monitor{ID: 1}, ports.CheckResult{Status: domain.StatusDown}); !errors.Is(err, failure) {
		t.Fatalf("record failure = %v", err)
	}
	if len(heartbeats.heartbeats) != 0 || len(regional.obs) != 0 || len(bus.events) != 0 {
		t.Fatal("failed commit produced effects")
	}
}

// fakeCheckSettings answers like the active revision of a hub with one monitor.
type fakeCheckSettings struct {
	read func(generation, revision int64) (*domain.LocalCheckSettings, error)
}

func (f fakeCheckSettings) ReadLocalCheck(_ context.Context, _, generation, revision int64) (*domain.LocalCheckSettings, error) {
	return f.read(generation, revision)
}

func TestRecordCapturesExecutedRevisionAndGeneration(t *testing.T) {
	ctx := context.Background()
	heartbeats, regional, bus := newFakeHeartbeatRepo(), newFakeRegionalRepo(), newFakeBus()
	assignments := healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{
		1: {MonitorID: 1, Assignments: []domain.ProbeAssignment{{MonitorID: 1, ProbeID: domain.LocalProbeID, Generation: 3}}},
	}}
	recorder := &fakeLocalHeartbeatRecorder{fakeRegionalRepo: regional, heartbeats: heartbeats}
	svc := NewHeartbeatService(heartbeats, bus)
	svc.SetRegionalRecorder(assignments, recorder)

	monitor := &domain.Monitor{ID: 1}
	checkResult := ports.CheckResult{
		Status:               domain.StatusUp,
		ConfigRevision:       5,
		AssignmentGeneration: 3,
	}

	if err := svc.Record(ctx, monitor, checkResult); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(recorder.attempts) != 1 {
		t.Fatalf("expected 1 attempt, got %d", len(recorder.attempts))
	}
	hb := recorder.attempts[0].Heartbeat
	if hb.ConfigRevision != 5 {
		t.Fatalf("expected ConfigRevision 5, got %d", hb.ConfigRevision)
	}
	if hb.AssignmentGeneration != 3 {
		t.Fatalf("expected AssignmentGeneration 3, got %d", hb.AssignmentGeneration)
	}
}

func TestRecordRejectsInFlightCheckOnGenerationMismatch(t *testing.T) {
	ctx := context.Background()
	heartbeats, regional, bus := newFakeHeartbeatRepo(), newFakeRegionalRepo(), newFakeBus()
	// Current DB state has generation 2 (bumped after assignment recreation).
	assignments := healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{
		1: {MonitorID: 1, Assignments: []domain.ProbeAssignment{{MonitorID: 1, ProbeID: domain.LocalProbeID, Generation: 2}}},
	}}
	recorder := &fakeLocalHeartbeatRecorder{fakeRegionalRepo: regional, heartbeats: heartbeats}
	svc := NewHeartbeatService(heartbeats, bus)
	svc.SetRegionalRecorder(assignments, recorder)

	// Check was scheduled and executed under generation 1.
	monitor := &domain.Monitor{ID: 1}
	checkResult := ports.CheckResult{
		Status:               domain.StatusUp,
		ConfigRevision:       1,
		AssignmentGeneration: 1,
	}

	err := svc.Record(ctx, monitor, checkResult)
	if !errors.Is(err, ports.ErrSettingsChanged) {
		t.Fatalf("expected ErrSettingsChanged on generation mismatch, got %v", err)
	}
	if len(recorder.attempts) != 0 || len(heartbeats.heartbeats) != 0 || len(bus.events) != 0 {
		t.Fatal("mismatched generation produced effects or events")
	}
}

func TestRecordRejectsInFlightCheckOnAssignmentRemoval(t *testing.T) {
	ctx := context.Background()
	heartbeats, regional, bus := newFakeHeartbeatRepo(), newFakeRegionalRepo(), newFakeBus()
	// Assignment set exists but local probe was removed.
	assignments := healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{
		1: {MonitorID: 1, Assignments: []domain.ProbeAssignment{{MonitorID: 1, ProbeID: "remote-probe", Generation: 1}}},
	}}
	recorder := &fakeLocalHeartbeatRecorder{fakeRegionalRepo: regional, heartbeats: heartbeats}
	svc := NewHeartbeatService(heartbeats, bus)
	svc.SetRegionalRecorder(assignments, recorder)

	monitor := &domain.Monitor{ID: 1}
	checkResult := ports.CheckResult{
		Status:               domain.StatusUp,
		ConfigRevision:       1,
		AssignmentGeneration: 1,
	}

	err := svc.Record(ctx, monitor, checkResult)
	if !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on removed local assignment, got %v", err)
	}
	if len(recorder.attempts) != 0 || len(heartbeats.heartbeats) != 0 || len(bus.events) != 0 {
		t.Fatal("removed assignment produced effects or events")
	}
}

// settingsChangeCase records results of one monitor while its settings change.
type settingsChangeCase struct {
	svc        *HeartbeatService
	recorder   *fakeLocalHeartbeatRecorder
	heartbeats *fakeHeartbeatRepo
	bus        *fakeBus
}

func newSettingsChangeCase(read func(generation, revision int64) (*domain.LocalCheckSettings, error)) settingsChangeCase {
	heartbeats, regional, bus := newFakeHeartbeatRepo(), newFakeRegionalRepo(), newFakeBus()
	assignments := healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{
		1: {MonitorID: 1, Assignments: []domain.ProbeAssignment{{MonitorID: 1, ProbeID: domain.LocalProbeID, Generation: 3}}},
		2: {MonitorID: 2, Assignments: []domain.ProbeAssignment{{MonitorID: 2, ProbeID: domain.LocalProbeID, Generation: 4}}},
	}}
	recorder := &fakeLocalHeartbeatRecorder{fakeRegionalRepo: regional, heartbeats: heartbeats}
	svc := NewHeartbeatService(heartbeats, bus)
	svc.SetRegionalRecorder(assignments, recorder)
	svc.SetCheckSettings(fakeCheckSettings{read})
	svc.SetMonitorNotificationRepo(newFakeMonitorNotifLinkRepo())
	return settingsChangeCase{svc, recorder, heartbeats, bus}
}

func TestRecordStoresAResultUnderTheActiveSettings(t *testing.T) {
	active := &domain.LocalCheckSettings{
		Revision: 9, Generation: 3, NotificationIDs: []int64{4, 6},
		Monitor:    domain.Monitor{Name: "new name", MaxRetries: 0, ResendInterval: 5},
		Escalation: &domain.EscalationStep{PolicyID: 2, StepOrder: 1, WaitMinutes: 10},
	}
	for _, revision := range []int64{0, 5, 9} {
		c := newSettingsChangeCase(func(generation, checked int64) (*domain.LocalCheckSettings, error) {
			if generation != 3 || checked != revision {
				t.Fatalf("asked for generation %d and revision %d", generation, checked)
			}
			return active, nil
		})
		// Nine retries were configured when the check started.
		monitor := &domain.Monitor{ID: 1, Name: "old name", MaxRetries: 9}
		status, err := c.svc.RecordCheck(t.Context(), monitor, ports.CheckResult{Status: domain.StatusDown, ConfigRevision: revision, AssignmentGeneration: 3})
		if err != nil || status != domain.StatusDown {
			t.Fatalf("revision %d: %v %v", revision, status, err)
		}
		commit := c.recorder.attempts[0]
		if commit.LegacyConfig || commit.Heartbeat.ConfigRevision != 9 || commit.Incident.ConfigRevision != 9 || commit.Alert.Message != "new name is DOWN" {
			t.Fatalf("revision %d: stored with old settings: %+v %+v", revision, commit, commit.Alert)
		}
		if len(commit.DeliveryIntents) != 2 || commit.DeliveryIntents[0].NotificationID != 4 || commit.DeliveryIntents[1].NotificationID != 6 || commit.DeliveryIntents[1].NotificationVersion != 9 {
			t.Fatalf("revision %d: alerts = %+v", revision, commit.DeliveryIntents)
		}
		if commit.Escalation == nil || commit.Escalation.PolicyID != 2 || !commit.Escalation.NextRunAt.Equal(commit.Heartbeat.Time.Add(10*time.Minute)) {
			t.Fatalf("revision %d: escalation = %+v", revision, commit.Escalation)
		}
		change := c.bus.events[len(c.bus.events)-1].Payload.(map[string]any)
		if published := change["monitor"].(*domain.Monitor); published.Name != "new name" || monitor.Name != "old name" {
			t.Fatalf("revision %d: published %q and changed the caller's monitor to %q", revision, published.Name, monitor.Name)
		}
	}
}

func TestRecordRefusesAResultOfOtherSettings(t *testing.T) {
	c := newSettingsChangeCase(func(int64, int64) (*domain.LocalCheckSettings, error) { return nil, ports.ErrSettingsChanged })
	err := c.svc.Record(t.Context(), &domain.Monitor{ID: 1}, ports.CheckResult{Status: domain.StatusUp, ConfigRevision: 3, AssignmentGeneration: 3})
	if !errors.Is(err, ports.ErrSettingsChanged) {
		t.Fatalf("error = %v", err)
	}
	if len(c.recorder.attempts) != 0 || len(c.heartbeats.heartbeats) != 0 || len(c.bus.events) != 0 {
		t.Fatal("the result had effects")
	}
}

// Both the settings and the transaction can say that the newest save is not applied yet.
func TestRecordWaitsForSavedSettings(t *testing.T) {
	for _, tc := range []struct {
		name          string
		notApplied    time.Duration
		inTransaction bool
		stored        bool
	}{
		{"moments", 700 * time.Millisecond, false, true},
		{"moments in the transaction", 700 * time.Millisecond, true, true},
		{"seconds", 14 * time.Second, true, true},
		{"never", time.Hour, false, false},
		{"never in the transaction", time.Hour, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				pending := func() error {
					if time.Since(start) < tc.notApplied {
						return ports.ErrSettingsNotApplied
					}
					return nil
				}
				c := newSettingsChangeCase(func(int64, int64) (*domain.LocalCheckSettings, error) {
					if !tc.inTransaction {
						if err := pending(); err != nil {
							return nil, err
						}
					}
					return &domain.LocalCheckSettings{Revision: 9, Generation: 3}, nil
				})
				if tc.inTransaction {
					c.recorder.beforeCommit = func() { c.recorder.commitErr = pending() }
				}
				err := c.svc.Record(t.Context(), &domain.Monitor{ID: 1}, ports.CheckResult{Status: domain.StatusDown, ConfigRevision: 8, AssignmentGeneration: 3})
				waited := time.Since(start)
				if !tc.stored {
					if !errors.Is(err, ports.ErrSettingsNotApplied) || waited < maxSettingsWait || waited > maxSettingsWait+time.Second || len(c.heartbeats.heartbeats) != 0 {
						t.Fatalf("after %v: %v, stored %d", waited, err, len(c.heartbeats.heartbeats))
					}
					return
				}
				if err != nil || len(c.heartbeats.heartbeats) != 1 || waited > tc.notApplied+100*time.Millisecond {
					t.Fatalf("after %v: %v, stored %d", waited, err, len(c.heartbeats.heartbeats))
				}
				if saved := c.heartbeats.heartbeats[0]; !saved.Time.Equal(start) {
					t.Fatalf("the result moved from %v to %v", start, saved.Time)
				}
			})
		})
	}
}

// A monitor can push again while its last push still waits for the settings.
func TestResultsOfAMonitorKeepTheirOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		c := newSettingsChangeCase(func(generation, _ int64) (*domain.LocalCheckSettings, error) {
			if generation == 3 && time.Since(start) < time.Second {
				return nil, ports.ErrSettingsNotApplied
			}
			return &domain.LocalCheckSettings{Revision: 9, Generation: generation}, nil
		})
		var gaveUp atomic.Int64
		var pushes sync.WaitGroup
		for n := range 8 {
			limit, status := time.Minute, domain.StatusDown
			if n == 2 {
				limit = 300 * time.Millisecond // This client does not wait so long.
			}
			if n%2 == 1 {
				status = domain.StatusUp
			}
			pushes.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				defer cancel()
				if err := c.svc.Record(ctx, &domain.Monitor{ID: 1}, ports.CheckResult{Status: status}); errors.Is(err, context.DeadlineExceeded) {
					gaveUp.Store(int64(time.Since(start)))
				} else if err != nil {
					t.Error(err)
				}
			})
			time.Sleep(20 * time.Millisecond)
		}
		before := time.Now()
		if err := c.svc.Record(t.Context(), &domain.Monitor{ID: 2}, ports.CheckResult{Status: domain.StatusUp}); err != nil || !time.Now().Equal(before) {
			t.Fatalf("another monitor had to wait %v: %v", time.Since(before), err)
		}
		pushes.Wait()
		stored := c.heartbeats.heartbeats[1:]
		arrived := make([]time.Duration, len(stored))
		for n, hb := range stored {
			arrived[n] = hb.Time.Sub(start)
		}
		if len(arrived) != 7 || !slices.IsSorted(arrived) || time.Duration(gaveUp.Load()) != 340*time.Millisecond {
			t.Fatalf("one client gave up after %v, results stored in this order: %v", time.Duration(gaveUp.Load()), arrived)
		}
	})
}
