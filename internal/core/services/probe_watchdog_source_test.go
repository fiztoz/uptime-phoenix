package services

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// This fake validates and persists transitions, versions and delivery effects.
// Database authority/atomicity is exercised separately against both real engines.
type watchdogSourceRepo struct {
	mu           sync.Mutex
	state        domain.ProbeWatchdogState
	deliveries   []domain.DeliveryIntent
	fail         error
	beforeCommit func(context.Context) error
}

func (r *watchdogSourceRepo) ReadWatchdog(context.Context, domain.ProbeWatchdogAuthority) (domain.ProbeWatchdogState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneWatchdogState(r.state), nil
}

func cloneWatchdogState(s domain.ProbeWatchdogState) domain.ProbeWatchdogState {
	if s.Incident != nil {
		v := *s.Incident
		s.Incident = &v
	}
	if s.LastEnqueuedAt != nil {
		v := *s.LastEnqueuedAt
		s.LastEnqueuedAt = &v
	}
	return s
}

func (r *watchdogSourceRepo) CommitWatchdog(ctx context.Context, a domain.ProbeWatchdogAuthority, v domain.ProbeWatchdogRecord) (domain.ProbeWatchdogState, error) {
	if r.beforeCommit != nil {
		if err := r.beforeCommit(ctx); err != nil {
			return domain.ProbeWatchdogState{}, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return domain.ProbeWatchdogState{}, r.fail
	}
	if r.state.Version != v.ExpectedVersion {
		return domain.ProbeWatchdogState{}, ports.ErrStaleLocalState
	}
	if err := domain.ValidateProbeWatchdogCommit(a.ProbeID, r.state, v); err != nil {
		return domain.ProbeWatchdogState{}, err
	}
	r.state.Version++
	r.state.ConfigRevision, r.state.Checkpoint, r.state.Status = v.ConfigRevision, v.Checkpoint, v.Status
	if v.Incident != nil {
		inc := *v.Incident
		r.state.Incident = &inc
		r.state.IncidentSeq++
	}
	if len(v.DeliveryIntents) != 0 {
		at := v.At
		if r.state.LastEnqueuedAt != nil && r.state.LastEnqueuedAt.After(at) {
			at = *r.state.LastEnqueuedAt
		}
		r.state.LastEnqueuedAt = &at
		r.deliveries = append(r.deliveries, v.DeliveryIntents...)
	}
	return cloneWatchdogState(r.state), nil
}

func watchdogSourceFixture(t *testing.T) (*ProbeWatchdogSource, *watchdogSourceRepo, domain.ProbeWatchdogAuthority, *domain.EdgeResolvedConfig) {
	t.Helper()
	repo := &watchdogSourceRepo{}
	source, err := NewProbeWatchdogSource(repo, "hub")
	if err != nil {
		t.Fatal(err)
	}
	a := domain.ProbeWatchdogAuthority{HubID: "11111111-1111-4111-8111-111111111111", ProbeID: "22222222-2222-4222-8222-222222222222", StreamID: "33333333-3333-4333-8333-333333333333", HealthGeneration: 1}
	c := &domain.EdgeResolvedConfig{Watchdog: domain.DefaultProbeWatchdogSettings(), Metadata: domain.ProbeConfigMetadata{ProbeConfigTarget: domain.ProbeConfigTarget{HubID: a.HubID, ProbeID: a.ProbeID}, Revision: 1}, Channels: map[int64]domain.EdgeResolvedChannel{1: {Notification: &domain.Notification{ID: 1, Active: true}, Version: 1}}}
	c.Watchdog.Enabled, c.Watchdog.NotificationIDs, c.Watchdog.ResendInterval = true, []int64{1}, 1
	return source, repo, a, c
}

var watchdogTestEpoch = time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC)

func watchdogInput(seconds int, health *bool) ProbeWatchdogInput {
	return ProbeWatchdogInput{Elapsed: time.Duration(seconds) * time.Second, At: watchdogTestEpoch.Add(time.Duration(seconds) * time.Second), Health: health}
}

func watchdogStep(t *testing.T, s *ProbeWatchdogSource, a domain.ProbeWatchdogAuthority, c *domain.EdgeResolvedConfig, seconds int, health *bool) domain.ProbeWatchdogState {
	t.Helper()
	v, err := s.Step(t.Context(), a, c, watchdogInput(seconds, health))
	if err != nil {
		t.Fatalf("step %d: %v", seconds, err)
	}
	return v
}

func watchdogAck(t *testing.T, r *watchdogSourceRepo) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	inc := *r.state.Incident
	inc.Status, inc.TransitionVersion = domain.AlertStatusAcked, inc.TransitionVersion+1
	at := watchdogTestEpoch.Add(100 * time.Second)
	inc.AckedAt, inc.AckCommandID, inc.AckActorDisplayName = &at, "44444444-4444-4444-8444-444444444444", "Operator"
	r.state.Incident = &inc
	r.state.Version++
	r.state.IncidentSeq++
}

func TestProbeWatchdogSourceLifecycleAndACK(t *testing.T) {
	s, r, a, c := watchdogSourceFixture(t)
	good, bad := true, false
	for _, seconds := range []int{0, 45, 89} {
		v := watchdogStep(t, s, a, c, seconds, nil)
		if v.Incident != nil || len(r.deliveries) != 0 {
			t.Fatal("loss opened before 90 seconds")
		}
	}
	opened := watchdogStep(t, s, a, c, 90, nil)
	if opened.Incident == nil || opened.Incident.Status != domain.AlertStatusFiring || len(r.deliveries) != 1 {
		t.Fatal("missing atomic opening", opened)
	}
	watchdogStep(t, s, a, c, 95, nil)
	if len(r.deliveries) != 1 {
		t.Fatal("resend throttle lost")
	}
	// A new applied channel version changes resend context, not outage identity.
	c.Metadata.Revision = 2
	ch := c.Channels[1]
	ch.Version = 2
	c.Channels[1] = ch
	resent := watchdogStep(t, s, a, c, 150, nil)
	if len(r.deliveries) != 2 || r.deliveries[1].NotificationVersion != 2 || resent.IncidentSeq != 1 || resent.Incident.SourceAlertID != opened.Incident.SourceAlertID {
		t.Fatal("resend created another transition")
	}
	watchdogStep(t, s, a, c, 165, &good)
	watchdogAck(t, r)
	watchdogStep(t, s, a, c, 180, &bad)
	for _, seconds := range []int{195, 210} {
		v := watchdogStep(t, s, a, c, seconds, &good)
		if v.Incident.Status != domain.AlertStatusAcked {
			t.Fatal("degraded frame did not interrupt recovery")
		}
	}
	resolved := watchdogStep(t, s, a, c, 225, &good)
	if resolved.Incident.Status != domain.AlertStatusResolved || resolved.Incident.TransitionVersion != 3 || resolved.Incident.AckCommandID == "" || resolved.Incident.SourceAlertID != opened.Incident.SourceAlertID || len(r.deliveries) != 3 || r.deliveries[2].SourceTransitionVersion != 3 {
		t.Fatal("ACK recovery lost identity or UP", resolved)
	}
	watchdogStep(t, s, a, c, 240, &good)
	if len(r.deliveries) != 3 {
		t.Fatal("duplicate recovery send")
	}
}

func TestProbeWatchdogSourceRejectedHealthCannotRecover(t *testing.T) {
	s, r, a, c := watchdogSourceFixture(t)
	good := true
	watchdogStep(t, s, a, c, 0, nil)
	watchdogStep(t, s, a, c, 90, nil)
	before := cloneWatchdogState(r.state)
	r.fail = ports.ErrConflict
	if _, err := s.Step(t.Context(), a, c, watchdogInput(105, &good)); !errors.Is(err, ports.ErrConflict) {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, r.state) {
		t.Fatal("rejected transaction published state")
	}
	r.fail = nil
	for _, seconds := range []int{120, 135} {
		v := watchdogStep(t, s, a, c, seconds, &good)
		if v.Incident.Status != domain.AlertStatusFiring {
			t.Fatal("rejected health advanced recovery", seconds)
		}
	}
	if v := watchdogStep(t, s, a, c, 150, &good); v.Incident.Status != domain.AlertStatusResolved || len(r.deliveries) != 2 {
		t.Fatal("accepted 30-second recovery missing")
	}
}

func TestProbeWatchdogSourceOpeningRetryAndConcurrentACK(t *testing.T) {
	s, r, a, c := watchdogSourceFixture(t)
	watchdogStep(t, s, a, c, 0, nil)
	r.fail = ports.ErrConflict
	if _, err := s.Step(t.Context(), a, c, watchdogInput(90, nil)); err == nil {
		t.Fatal("fault accepted")
	}
	if r.state.Incident != nil || len(r.deliveries) != 0 {
		t.Fatal("partial opening")
	}
	r.fail = nil
	watchdogStep(t, s, a, c, 90, nil)
	good := true
	watchdogStep(t, s, a, c, 105, &good)
	watchdogStep(t, s, a, c, 120, &good)
	first := true
	r.beforeCommit = func(context.Context) error {
		if first {
			first = false
			watchdogAck(t, r)
		}
		return nil
	}
	v := watchdogStep(t, s, a, c, 135, &good)
	if v.Incident.Status != domain.AlertStatusResolved || v.Incident.TransitionVersion != 3 || v.Incident.AckCommandID == "" || len(r.deliveries) != 2 {
		t.Fatal("CAS retry lost ACK or committed duplicate effects")
	}
}

func TestProbeWatchdogSourceDisableRestartAndClockRollback(t *testing.T) {
	s, r, a, c := watchdogSourceFixture(t)
	good := true
	watchdogStep(t, s, a, c, 0, nil)
	opened := watchdogStep(t, s, a, c, 90, nil)
	watchdogStep(t, s, a, c, 105, &good)
	watchdogAck(t, r)
	// A fresh process must rebuild its healthy streak and retain the same incident.
	s, _ = NewProbeWatchdogSource(r, "hub")
	for _, seconds := range []int{0, 15, 30} {
		in := watchdogInput(seconds, &good)
		in.At = watchdogTestEpoch.Add(-time.Hour)
		v, err := s.Step(t.Context(), a, c, in)
		if err != nil {
			t.Fatal(err)
		}
		if v.Incident.SourceAlertID != opened.Incident.SourceAlertID || seconds < 30 && v.Incident.Status != domain.AlertStatusAcked {
			t.Fatal("restart inherited recovery or changed identity")
		}
		if seconds == 30 && v.Incident.Status != domain.AlertStatusResolved {
			t.Fatal("monotonic recovery broken by wall clock rollback")
		}
	}
	watchdogStep(t, s, a, c, 120, nil)
	watchdogAck(t, r)
	c.Watchdog.Enabled = false
	disabled := watchdogStep(t, s, a, c, 121, nil)
	if disabled.Status != domain.ProbeWatchdogUnarmed || disabled.Incident.Status != domain.AlertStatusResolved || disabled.Incident.AckCommandID == "" || len(r.deliveries) != 3 {
		t.Fatal("disable manufactured healthy delivery", disabled, len(r.deliveries))
	}
	c.Watchdog.Enabled = true
	watchdogStep(t, s, a, c, 500, nil)
	watchdogStep(t, s, a, c, 589, nil)
	if len(r.deliveries) != 3 {
		t.Fatal("re-enable inherited elapsed outage")
	}
	watchdogStep(t, s, a, c, 590, nil)
	if len(r.deliveries) != 4 {
		t.Fatal("fresh grace did not expire")
	}
}

func TestProbeWatchdogSourceRestartRetainsMeasuredLoss(t *testing.T) {
	s, r, a, c := watchdogSourceFixture(t)
	watchdogStep(t, s, a, c, 0, nil)
	watchdogStep(t, s, a, c, 60, nil)
	s, _ = NewProbeWatchdogSource(r, "hub")
	for _, seconds := range []int{0, 29} {
		if v := watchdogStep(t, s, a, c, seconds, nil); v.Incident != nil {
			t.Fatal("uncertain restart gap counted as loss")
		}
	}
	if v := watchdogStep(t, s, a, c, 30, nil); v.Incident == nil || len(r.deliveries) != 1 {
		t.Fatal("measured checkpoint lost on restart")
	}
}

// An alert that reached nobody stays due. That happens without an active channel, and when
// a waiting alert is dropped because somebody changed its channel.
func TestProbeWatchdogSourceTellsWhoWasNotTold(t *testing.T) {
	good := true
	told := func(r *watchdogSourceRepo) (channels []int64) {
		for _, d := range r.deliveries {
			channels = append(channels, d.NotificationID)
		}
		r.deliveries = nil
		return channels
	}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, r *watchdogSourceRepo, step func(seconds int, health *bool), turn func(channel int64, on bool))
	}{
		{"channel turned on during the outage", func(t *testing.T, r *watchdogSourceRepo, step func(int, *bool), turn func(int64, bool)) {
			turn(1, false)
			turn(2, false)
			step(90, nil)
			step(95, nil)
			if got := told(r); got != nil {
				t.Fatalf("told %v without an active channel", got)
			}
			turn(2, true)
			step(100, nil)
			step(105, nil)
			turn(1, true)
			step(110, nil)
			if got := told(r); !slices.Equal(got, []int64{2}) {
				t.Fatalf("told %v; want channel 2 once", got)
			}
		}},
		{"second outage", func(t *testing.T, r *watchdogSourceRepo, step func(int, *bool), turn func(int64, bool)) {
			step(90, nil)
			for _, seconds := range []int{100, 115, 130} {
				step(seconds, &good)
			}
			turn(1, false)
			turn(2, false)
			told(r)
			step(300, nil)
			if r.state.Incident.Status != domain.AlertStatusFiring || told(r) != nil {
				t.Fatalf("second outage: %+v", r.state.Incident)
			}
			turn(1, true)
			step(305, nil)
			step(310, nil)
			if got := told(r); !slices.Equal(got, []int64{1}) {
				t.Fatalf("told %v; want channel 1 once", got)
			}
		}},
		{"dropped for one channel", func(t *testing.T, r *watchdogSourceRepo, step func(int, *bool), turn func(int64, bool)) {
			step(90, nil)
			if got := told(r); !slices.Equal(got, []int64{1, 2}) {
				t.Fatalf("told %v; want both channels", got)
			}
			turn(2, false)
			r.state.DroppedChannels = []int64{2}
			step(95, nil)
			if got := told(r); got != nil {
				t.Fatalf("told %v while channel 2 is off", got)
			}
			turn(2, true)
			step(100, nil)
			r.state.DroppedChannels = nil // Its new alert waits now.
			step(105, nil)
			if got := told(r); !slices.Equal(got, []int64{2}) {
				t.Fatalf("told %v; want channel 2 once", got)
			}
		}},
		{"acknowledged", func(t *testing.T, r *watchdogSourceRepo, step func(int, *bool), turn func(int64, bool)) {
			turn(1, false)
			turn(2, false)
			step(90, nil)
			watchdogAck(t, r)
			turn(1, true)
			step(95, nil)
			if got := told(r); got != nil {
				t.Fatalf("told %v after somebody took over", got)
			}
		}},
		{"probe comes back", func(t *testing.T, r *watchdogSourceRepo, step func(int, *bool), turn func(int64, bool)) {
			turn(1, false)
			turn(2, false)
			step(90, nil)
			step(95, &good)
			turn(1, true)
			step(100, &good)
			if got := told(r); got != nil {
				t.Fatalf("told %v about an outage that ends", got)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r, a, c := watchdogSourceFixture(t)
			c.Channels[2] = domain.EdgeResolvedChannel{Notification: &domain.Notification{ID: 2, Active: true}, Version: 1}
			c.Watchdog.NotificationIDs, c.Watchdog.ResendInterval = []int64{1, 2}, 0
			step := func(seconds int, health *bool) { watchdogStep(t, s, a, c, seconds, health) }
			step(0, nil)
			tc.run(t, r, step, func(channel int64, on bool) { c.Channels[channel].Notification.Active = on })
		})
	}
}

// The only channel can be replaced before the alert was sent. Then the new one gets it. But
// a new channel gets nothing if somebody else was told.
func TestProbeWatchdogSourceTellsAnotherChannel(t *testing.T) {
	for _, nobody := range []bool{true, false} {
		s, r, a, c := watchdogSourceFixture(t)
		c.Channels[2] = domain.EdgeResolvedChannel{Notification: &domain.Notification{ID: 2, Active: true}, Version: 1}
		c.Watchdog.NotificationIDs, c.Watchdog.ResendInterval = []int64{1}, 0
		watchdogStep(t, s, a, c, 0, nil)
		watchdogStep(t, s, a, c, 90, nil)
		c.Watchdog.NotificationIDs = []int64{2}
		r.deliveries, r.state.DroppedChannels, r.state.NobodyTold = nil, []int64{1}, nobody
		watchdogStep(t, s, a, c, 95, nil)
		if len(r.deliveries) == 1 != nobody || nobody && r.deliveries[0].NotificationID != 2 {
			t.Fatalf("nobody told: %v, alerts: %+v", nobody, r.deliveries)
		}
	}
}
