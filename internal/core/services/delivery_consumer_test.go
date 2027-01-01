package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// fakeDeliveryOutboxRepo implements ports.LocalDeliveryQueue in-memory for testing,
// without ClaimDeliveries.
type fakeDeliveryOutboxRepo struct {
	ports.LocalDeliveryQueue
	mu         sync.Mutex
	intents    map[string]*domain.QueuedDelivery
	finishLogs []domain.DeliveryResult
	looks      int // for the longest due alert
}

func newFakeDeliveryOutboxRepo() *fakeDeliveryOutboxRepo {
	return &fakeDeliveryOutboxRepo{
		intents: make(map[string]*domain.QueuedDelivery),
	}
}

// due returns what can be claimed, the longest due first.
func (r *fakeDeliveryOutboxRepo) due(probeID string, at time.Time) []*domain.QueuedDelivery {
	var due []*domain.QueuedDelivery
	for _, intent := range r.intents {
		if intent.ProbeID == probeID && !at.Before(intent.AvailableAt) && (intent.Status == domain.DeliveryStatusPending ||
			intent.Status == domain.DeliveryStatusRetrying ||
			(intent.Status == domain.DeliveryStatusLeased && intent.LeaseUntil != nil && at.After(*intent.LeaseUntil))) {
			due = append(due, intent)
		}
	}
	slices.SortFunc(due, func(a, b *domain.QueuedDelivery) int {
		return cmp.Or(a.AvailableAt.Compare(b.AvailableAt), cmp.Compare(a.DeliveryID, b.DeliveryID))
	})
	return due
}

func (r *fakeDeliveryOutboxRepo) OldestDueDelivery(_ context.Context, probeID string, at time.Time) (time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.looks++
	if due := r.due(probeID, at); len(due) > 0 {
		return due[0].AvailableAt, nil
	}
	return time.Time{}, nil
}

func (r *fakeDeliveryOutboxRepo) ClaimNextDelivery(_ context.Context, probeID string, at, since time.Time, lease time.Duration, busy []int64) (*domain.QueuedDelivery, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, intent := range r.due(probeID, at) {
		if intent.AvailableAt.Before(since) || slices.Contains(busy, intent.NotificationID) {
			continue
		}
		until := at.Add(lease)
		intent.Status = domain.DeliveryStatusLeased
		intent.Attempt++
		intent.LeaseToken = fmt.Sprintf("token-%d", intent.Attempt)
		intent.LeasedAt = &at
		intent.LeaseUntil = &until
		claimed := *intent
		return &claimed, nil
	}
	return nil, nil
}

func (r *fakeDeliveryOutboxRepo) FinishDelivery(_ context.Context, claim domain.DeliveryClaim, result domain.DeliveryResult) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	intent, ok := r.intents[claim.DeliveryID]
	if !ok {
		return ports.ErrNotFound
	}
	if intent.Attempt != claim.Attempt || intent.LeaseToken != claim.LeaseToken {
		return ports.ErrConflict
	}
	intent.Status = result.Status
	intent.OutcomeAt = &result.At
	if result.ErrorCode != "" {
		intent.ErrorCode = result.ErrorCode
	}
	if result.Status == domain.DeliveryStatusRetrying {
		intent.AvailableAt = result.RetryAt
	}
	r.finishLogs = append(r.finishLogs, result)
	return nil
}

func (r *fakeDeliveryOutboxRepo) GetDeliveryIntent(_ context.Context, probeID, deliveryID string) (*domain.QueuedDelivery, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	intent, ok := r.intents[deliveryID]
	if !ok || intent.ProbeID != probeID {
		return nil, ports.ErrNotFound
	}
	cp := *intent
	return &cp, nil
}

type mockSender struct {
	mu     sync.Mutex
	alerts []domain.AlertContext
	err    error
}

func (s *mockSender) Type() string                    { return "mock" }
func (s *mockSender) Validate(_ map[string]any) error { return nil }
func (s *mockSender) Send(_ context.Context, _ map[string]any, alert domain.AlertContext) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.alerts = append(s.alerts, alert)
	return s.err
}

func (s *mockSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.alerts)
}

type fakeProbeAssignmentRepo struct {
	sets map[int64]*domain.MonitorProbeAssignments
}

func (r *fakeProbeAssignmentRepo) InitializeLocal(_ context.Context, _ int64) (*domain.MonitorProbeAssignments, error) {
	return nil, nil
}

func (r *fakeProbeAssignmentRepo) GetByMonitorID(_ context.Context, monitorID int64) (*domain.MonitorProbeAssignments, error) {
	s, ok := r.sets[monitorID]
	if !ok {
		return nil, ports.ErrNotFound
	}
	return s, nil
}

func (r *fakeProbeAssignmentRepo) Replace(_ context.Context, _ int64, _ int64, _ []string, _ domain.HealthPolicy) (*domain.MonitorProbeAssignments, error) {
	return nil, nil
}

func (r *fakeProbeAssignmentRepo) Restore(_ context.Context, _ int64, _ int64, _ []string, _ domain.HealthPolicy, _ domain.AlertDelivery, _ []domain.ProbeAssignmentBinding) (*domain.MonitorProbeAssignments, error) {
	return nil, nil
}

func (r *fakeProbeAssignmentRepo) ExecutableByLocal(_ context.Context, _ []int64) (map[int64]int64, error) {
	return nil, nil
}

func (r *fakeProbeAssignmentRepo) ListHistory(_ context.Context, _ int64, _, _ time.Time) ([]domain.AssignmentInterval, error) {
	return nil, nil
}

type consumerTestActivationRepo struct {
	active map[string]*domain.ProbeActiveConfig
}

func (r *consumerTestActivationRepo) GetActive(_ context.Context, probeID string) (*domain.ProbeActiveConfig, error) {
	a, ok := r.active[probeID]
	if !ok {
		return nil, ports.ErrNotFound
	}
	return a, nil
}

func (r *consumerTestActivationRepo) GetReceipt(_ context.Context, _ string, _ int64) (*domain.ProbeActiveConfig, error) {
	return nil, ports.ErrNotFound
}

func (r *consumerTestActivationRepo) ActivateLocal(_ context.Context, _ ports.LocalActivationParams) (*domain.ProbeActiveConfig, error) {
	return nil, nil
}

type consumerTestIncidentRepo struct {
	incidents map[string]*domain.RegionalIncident
}

func (r *consumerTestIncidentRepo) PutIncident(_ context.Context, inc *domain.RegionalIncident) error {
	r.incidents[inc.SourceAlertID] = inc
	return nil
}

func (r *consumerTestIncidentRepo) GetIncident(_ context.Context, sourceAlertID string) (*domain.RegionalIncident, error) {
	inc, ok := r.incidents[sourceAlertID]
	if !ok {
		return nil, ports.ErrNotFound
	}
	return inc, nil
}

func (r *consumerTestIncidentRepo) ListIncidentsByMonitor(_ context.Context, _ int64) ([]domain.RegionalIncident, error) {
	return nil, nil
}

type consumerMaintenanceChecker struct {
	active map[int64]bool
}

func (m *consumerMaintenanceChecker) IsActive(_ context.Context, monitorID int64) (bool, error) {
	if m == nil || m.active == nil {
		return false, nil
	}
	return m.active[monitorID], nil
}

func TestDeliveryConsumer_Reconcile_ExpiredLease(t *testing.T) {
	ctx := context.Background()
	outbox := newFakeDeliveryOutboxRepo()
	sender := &mockSender{}
	notifs := newFakeNotifRepo()

	consumer := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
	consumer.RegisterSender(sender)

	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	consumer.now = func() time.Time { return now }

	expired := now.Add(-1 * time.Minute)
	delivery := domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{
			DeliveryID: "d-1",
			ProbeID:    domain.LocalProbeID,
		},
		Status:     domain.DeliveryStatusLeased,
		Attempt:    1,
		LeaseToken: "token-1",
		LeaseUntil: &expired,
	}

	outbox.intents[delivery.DeliveryID] = &delivery
	err := consumer.ProcessOne(ctx, delivery)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if sender.count() != 0 {
		t.Errorf("sender called %d times; want 0 for expired lease", sender.count())
	}
	if len(outbox.finishLogs) != 0 {
		t.Errorf("finish called %d times; want 0 for dropped expired lease", len(outbox.finishLogs))
	}
}

func TestDeliveryConsumer_Reconcile_AssignmentSuperseded(t *testing.T) {
	ctx := context.Background()
	outbox := newFakeDeliveryOutboxRepo()
	sender := &mockSender{}
	notifs := newFakeNotifRepo()

	assignments := &fakeProbeAssignmentRepo{
		sets: map[int64]*domain.MonitorProbeAssignments{
			1: {
				MonitorID: 1,
				Assignments: []domain.ProbeAssignment{
					{
						MonitorID:  1,
						ProbeID:    domain.LocalProbeID,
						Generation: 2, // generation bumped!
					},
				},
			},
		},
	}

	consumer := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
	consumer.SetAssignmentRepository(assignments)
	consumer.RegisterSender(sender)

	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	until := now.Add(5 * time.Minute)
	consumer.now = func() time.Time { return now }

	delivery := domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{
			DeliveryID: "d-1",
			ProbeID:    domain.LocalProbeID,
		},
		MonitorID:            1,
		AssignmentGeneration: 1, // older generation!
		Status:               domain.DeliveryStatusLeased,
		Attempt:              1,
		LeaseToken:           "token-1",
		LeaseUntil:           &until,
	}
	outbox.intents["d-1"] = &delivery

	err := consumer.ProcessOne(ctx, delivery)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if sender.count() != 0 {
		t.Errorf("sender called %d times; want 0", sender.count())
	}
	if len(outbox.finishLogs) != 1 || outbox.finishLogs[0].Status != domain.DeliveryStatusSuperseded {
		t.Fatalf("finishLogs = %#v; want 1 superseded", outbox.finishLogs)
	}
}

func TestDeliveryConsumer_Reconcile_ChannelVersionRotated(t *testing.T) {
	ctx := context.Background()
	outbox := newFakeDeliveryOutboxRepo()
	sender := &mockSender{}
	notifs := newFakeNotifRepo()

	activations := &consumerTestActivationRepo{
		active: map[string]*domain.ProbeActiveConfig{
			domain.LocalProbeID: {
				Revision: 5, // active revision rotated to 5!
			},
		},
	}

	consumer := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
	consumer.SetActivationRepository(activations)
	consumer.RegisterSender(sender)

	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	until := now.Add(5 * time.Minute)
	consumer.now = func() time.Time { return now }

	delivery := domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{
			DeliveryID:          "d-1",
			ProbeID:             domain.LocalProbeID,
			NotificationVersion: 4, // older revision!
		},
		MonitorID:            1,
		AssignmentGeneration: 1,
		Status:               domain.DeliveryStatusLeased,
		Attempt:              1,
		LeaseToken:           "token-1",
		LeaseUntil:           &until,
	}
	outbox.intents["d-1"] = &delivery

	err := consumer.ProcessOne(ctx, delivery)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if sender.count() != 0 {
		t.Errorf("sender called %d times; want 0 for rotated channel version", sender.count())
	}
	if len(outbox.finishLogs) != 1 || outbox.finishLogs[0].Status != domain.DeliveryStatusSuperseded {
		t.Fatalf("finishLogs = %#v; want 1 superseded", outbox.finishLogs)
	}
}

func TestDeliveryConsumer_Reconcile_ChannelDisabled(t *testing.T) {
	ctx := context.Background()
	outbox := newFakeDeliveryOutboxRepo()
	sender := &mockSender{}
	notifs := newFakeNotifRepo()

	notif := &domain.Notification{
		UserID: 1,
		Type:   "mock",
		Active: false, // disabled!
	}
	_ = notifs.Create(ctx, notif)

	consumer := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
	consumer.RegisterSender(sender)

	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	until := now.Add(5 * time.Minute)
	consumer.now = func() time.Time { return now }

	delivery := domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{
			DeliveryID:     "d-1",
			ProbeID:        domain.LocalProbeID,
			NotificationID: notif.ID,
		},
		MonitorID:            1,
		AssignmentGeneration: 1,
		Status:               domain.DeliveryStatusLeased,
		Attempt:              1,
		LeaseToken:           "token-1",
		LeaseUntil:           &until,
	}
	outbox.intents["d-1"] = &delivery

	err := consumer.ProcessOne(ctx, delivery)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if sender.count() != 0 {
		t.Errorf("sender called %d times; want 0 for disabled channel", sender.count())
	}
	if len(outbox.finishLogs) != 1 || outbox.finishLogs[0].Status != domain.DeliveryStatusSuperseded {
		t.Fatalf("finishLogs = %#v; want 1 superseded", outbox.finishLogs)
	}
}

func TestDeliveryConsumer_Reconcile_MaintenanceSuppressed(t *testing.T) {
	ctx := context.Background()
	outbox := newFakeDeliveryOutboxRepo()
	sender := &mockSender{}
	notifs := newFakeNotifRepo()

	notif := &domain.Notification{
		UserID: 1,
		Type:   "mock",
		Active: true,
	}
	_ = notifs.Create(ctx, notif)

	maint := &consumerMaintenanceChecker{active: map[int64]bool{1: true}}

	consumer := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
	consumer.SetMaintenanceChecker(maint)
	consumer.RegisterSender(sender)

	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	until := now.Add(5 * time.Minute)
	consumer.now = func() time.Time { return now }

	delivery := domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{
			DeliveryID:     "d-1",
			ProbeID:        domain.LocalProbeID,
			NotificationID: notif.ID,
		},
		MonitorID:            1,
		AssignmentGeneration: 1,
		Status:               domain.DeliveryStatusLeased,
		Attempt:              1,
		LeaseToken:           "token-1",
		LeaseUntil:           &until,
	}
	outbox.intents["d-1"] = &delivery

	err := consumer.ProcessOne(ctx, delivery)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if sender.count() != 0 {
		t.Errorf("sender called %d times; want 0 during maintenance", sender.count())
	}
	if len(outbox.finishLogs) != 1 || outbox.finishLogs[0].Status != domain.DeliveryStatusSuperseded {
		t.Fatalf("finishLogs = %#v; want 1 superseded", outbox.finishLogs)
	}
}

func TestDeliveryConsumer_Reconcile_OldDownAfterRecovery_DelayedSummary(t *testing.T) {
	ctx := context.Background()
	outbox := newFakeDeliveryOutboxRepo()
	sender := &mockSender{}
	notifs := newFakeNotifRepo()

	notif := &domain.Notification{
		UserID: 1,
		Type:   "mock",
		Active: true,
	}
	_ = notifs.Create(ctx, notif)

	startedAt := time.Date(2026, 9, 19, 9, 50, 0, 0, time.UTC)
	resolvedAt := time.Date(2026, 9, 19, 9, 55, 0, 0, time.UTC)

	incidents := &consumerTestIncidentRepo{
		incidents: map[string]*domain.RegionalIncident{
			"alert-1": {
				SourceAlertID: "alert-1",
				Status:        domain.AlertStatusResolved, // incident resolved while DOWN was leased!
				StartedAt:     startedAt,
				ResolvedAt:    &resolvedAt,
			},
		},
	}

	consumer := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
	consumer.SetIncidentRepository(incidents)
	consumer.RegisterSender(sender)

	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	until := now.Add(5 * time.Minute)
	consumer.now = func() time.Time { return now }

	delivery := domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{
			DeliveryID:     "d-1",
			SourceAlertID:  "alert-1",
			ProbeID:        domain.LocalProbeID,
			NotificationID: notif.ID,
			EventKind:      domain.DeliveryEventStatusChange,
		},
		MonitorID:            1,
		AssignmentGeneration: 1,
		CheckStatus:          domain.StatusDown,
		StartedAt:            startedAt,
		Status:               domain.DeliveryStatusLeased,
		Attempt:              1,
		LeaseToken:           "token-1",
		LeaseUntil:           &until,
	}
	outbox.intents["d-1"] = &delivery

	err := consumer.ProcessOne(ctx, delivery)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 1. The old DOWN delivery was marked superseded in outbox.
	if len(outbox.finishLogs) != 1 || outbox.finishLogs[0].Status != domain.DeliveryStatusSuperseded {
		t.Fatalf("finishLogs = %#v; want 1 superseded", outbox.finishLogs)
	}

	// Recovery commits a separate durable summary. Processing the obsolete DOWN
	// must never perform untracked provider I/O.
	if sender.count() != 0 {
		t.Fatalf("sender called %d times for superseded DOWN; want 0", sender.count())
	}
}

// A recovery message can wait for its retry until the monitor is down again.
func TestDeliveryConsumer_Reconcile_OldRecovery(t *testing.T) {
	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	started, resolved, until := now.Add(-10*time.Minute), now.Add(-5*time.Minute), now.Add(5*time.Minute)
	for name, tc := range map[string]struct {
		kind string
		open string // the outage that is open now
		sent int
	}{
		"down again":              {domain.DeliveryEventStatusChange, "alert-2", 0},
		"still up":                {domain.DeliveryEventStatusChange, "", 1},
		"summary of the outage":   {domain.DeliveryEventIncidentSummary, "alert-2", 1},
		"its own alert is closed": {domain.DeliveryEventStatusChange, "alert-1", 1}, // a moment later
	} {
		t.Run(name, func(t *testing.T) {
			outbox, sender, notifs, alerts := newFakeDeliveryOutboxRepo(), &mockSender{}, newFakeNotifRepo(), newFakeAlertRepo()
			notif := &domain.Notification{UserID: 1, Type: "mock", Active: true}
			_ = notifs.Create(t.Context(), notif)
			if tc.open != "" {
				monitorID := int64(1)
				if err := alerts.Create(t.Context(), &domain.Alert{MonitorID: 1, OpenMonitorID: &monitorID, SourceAlertID: tc.open, Status: domain.AlertStatusFiring, FiredAt: now}); err != nil {
					t.Fatal(err)
				}
			}
			consumer := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
			consumer.SetAlertRepository(alerts)
			consumer.SetIncidentRepository(&consumerTestIncidentRepo{incidents: map[string]*domain.RegionalIncident{
				"alert-1": {SourceAlertID: "alert-1", Status: domain.AlertStatusResolved, StartedAt: started, ResolvedAt: &resolved},
			}})
			consumer.RegisterSender(sender)
			consumer.now = func() time.Time { return now }
			delivery := domain.QueuedDelivery{
				DeliveryIntent: domain.DeliveryIntent{DeliveryID: "d-1", SourceAlertID: "alert-1", ProbeID: domain.LocalProbeID, NotificationID: notif.ID, EventKind: tc.kind},
				MonitorID:      1, AssignmentGeneration: 1, CheckStatus: domain.StatusUp, StartedAt: started, ResolvedAt: &resolved,
				Status: domain.DeliveryStatusLeased, Attempt: 2, LeaseToken: "token-1", LeaseUntil: &until,
			}
			outbox.intents["d-1"] = &delivery
			if err := consumer.ProcessOne(t.Context(), delivery); err != nil {
				t.Fatal(err)
			}
			want := domain.DeliveryStatusSuperseded
			if tc.sent == 1 {
				want = domain.DeliveryStatusSent
			}
			if sender.count() != tc.sent || len(outbox.finishLogs) != 1 || outbox.finishLogs[0].Status != want {
				t.Fatalf("sent %d messages, outcome %+v; want %d and %s", sender.count(), outbox.finishLogs, tc.sent, want)
			}
		})
	}
}

func TestDeliveryConsumer_SendSuccess(t *testing.T) {
	ctx := context.Background()
	outbox := newFakeDeliveryOutboxRepo()
	sender := &mockSender{}
	notifs := newFakeNotifRepo()

	notif := &domain.Notification{
		UserID: 1,
		Type:   "mock",
		Active: true,
	}
	_ = notifs.Create(ctx, notif)

	consumer := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
	consumer.RegisterSender(sender)

	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	until := now.Add(5 * time.Minute)
	consumer.now = func() time.Time { return now }

	delivery := domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{
			DeliveryID:     "d-1",
			SourceAlertID:  "alert-1",
			ProbeID:        domain.LocalProbeID,
			NotificationID: notif.ID,
			EventKind:      domain.DeliveryEventStatusChange,
		},
		MonitorID:            1,
		AssignmentGeneration: 1,
		CheckStatus:          domain.StatusDown,
		CheckOutput:          "Connection refused",
		StartedAt:            now.Add(-2 * time.Minute),
		Status:               domain.DeliveryStatusLeased,
		Attempt:              1,
		LeaseToken:           "token-1",
		LeaseUntil:           &until,
	}
	outbox.intents["d-1"] = &delivery

	err := consumer.ProcessOne(ctx, delivery)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if sender.count() != 1 {
		t.Fatalf("sender called %d times; want 1", sender.count())
	}
	if len(outbox.finishLogs) != 1 || outbox.finishLogs[0].Status != domain.DeliveryStatusSent {
		t.Fatalf("finishLogs = %#v; want 1 sent", outbox.finishLogs)
	}
}

// An outage can go on while the hub is changed from queued to direct sending. The direct
// sender announces every open alert that nobody has sent yet, and only those.
func TestDeliveryConsumer_OutageGoesOnWithoutTheQueue(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		change func(*domain.QueuedDelivery)
		direct int
	}{
		{"queue sent the alert", nil, func(*domain.QueuedDelivery) {}, 0},
		{"queue could not send it", errors.New("connection refused"), func(*domain.QueuedDelivery) {}, 1},
		{"queue sent an escalation step", nil, func(d *domain.QueuedDelivery) { d.EscalationStep = 1 }, 1},
		{"queue sent an alert of an older outage", nil, func(d *domain.QueuedDelivery) { d.SourceAlertID = "alert-0" }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			outbox, notifs, alerts := newFakeDeliveryOutboxRepo(), newFakeNotifRepo(), newFakeAlertRepo()
			channel := &domain.Notification{UserID: 1, Type: "mock", Active: true}
			if err := notifs.Create(ctx, channel); err != nil {
				t.Fatal(err)
			}
			monitorID := int64(1)
			if err := alerts.Create(ctx, &domain.Alert{SourceAlertID: "alert-1", MonitorID: monitorID, OpenMonitorID: &monitorID, Status: domain.AlertStatusFiring, FiredAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			consumer := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
			consumer.RegisterSender(&mockSender{err: tc.err})
			consumer.SetAlertRepository(alerts)
			until := time.Now().UTC().Add(time.Minute)
			delivery := domain.QueuedDelivery{
				DeliveryIntent: domain.DeliveryIntent{DeliveryID: "d-1", SourceAlertID: "alert-1", ProbeID: domain.LocalProbeID, NotificationID: channel.ID, EventKind: domain.DeliveryEventStatusChange},
				MonitorID:      monitorID, AssignmentGeneration: 1, CheckStatus: domain.StatusDown,
				Status: domain.DeliveryStatusLeased, Attempt: 1, LeaseToken: "token-1", LeaseUntil: &until,
			}
			tc.change(&delivery)
			outbox.intents["d-1"] = &delivery
			if err := consumer.ProcessOne(ctx, delivery); err != nil {
				t.Fatal(err)
			}

			direct := &fakeNotifier{}
			dispatcher := NewNotificationDispatcher(direct, &fakeMaintenance{})
			dispatcher.SetAlertLifecycle(NewAlertService(alerts))
			down := domain.StatusDown
			for range 3 {
				dispatcher.OnHeartbeat(ctx, &domain.Monitor{ID: monitorID, Active: true}, &domain.Heartbeat{MonitorID: monitorID, Status: down}, &down)
			}
			if direct.count() != tc.direct {
				t.Fatalf("sent directly %d times; want %d", direct.count(), tc.direct)
			}
		})
	}
}

func TestDeliveryConsumer_SendTransientError_Backoff(t *testing.T) {
	ctx := context.Background()
	outbox := newFakeDeliveryOutboxRepo()
	sender := &mockSender{err: errors.New("dial tcp: i/o timeout")}
	notifs := newFakeNotifRepo()

	notif := &domain.Notification{
		UserID: 1,
		Type:   "mock",
		Active: true,
	}
	_ = notifs.Create(ctx, notif)

	consumer := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
	consumer.RegisterSender(sender)

	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	until := now.Add(5 * time.Minute)
	consumer.now = func() time.Time { return now }

	delivery := domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{
			DeliveryID:     "d-1",
			SourceAlertID:  "alert-1",
			ProbeID:        domain.LocalProbeID,
			NotificationID: notif.ID,
			EventKind:      domain.DeliveryEventStatusChange,
		},
		MonitorID:            1,
		AssignmentGeneration: 1,
		CheckStatus:          domain.StatusDown,
		Status:               domain.DeliveryStatusLeased,
		Attempt:              1,
		LeaseToken:           "token-1",
		LeaseUntil:           &until,
	}
	outbox.intents["d-1"] = &delivery

	err := consumer.ProcessOne(ctx, delivery)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(outbox.finishLogs) != 1 {
		t.Fatalf("finishLogs count = %d; want 1", len(outbox.finishLogs))
	}
	res := outbox.finishLogs[0]
	if res.Status != domain.DeliveryStatusRetrying {
		t.Errorf("status = %q; want %q", res.Status, domain.DeliveryStatusRetrying)
	}
	if res.ErrorCode != domain.ErrCodeNetworkTimeout {
		t.Errorf("error code = %q; want %q", res.ErrorCode, domain.ErrCodeNetworkTimeout)
	}
	if !res.RetryAt.After(now) {
		t.Errorf("retryAt = %s; want > now (%s)", res.RetryAt, now)
	}
}

func TestDeliveryConsumer_SendPermanentError_Failed(t *testing.T) {
	ctx := context.Background()
	outbox := newFakeDeliveryOutboxRepo()
	sender := &mockSender{err: errors.New("401 Unauthorized: token invalid")}
	notifs := newFakeNotifRepo()

	notif := &domain.Notification{
		UserID: 1,
		Type:   "mock",
		Active: true,
	}
	_ = notifs.Create(ctx, notif)

	consumer := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
	consumer.RegisterSender(sender)

	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	until := now.Add(5 * time.Minute)
	consumer.now = func() time.Time { return now }

	delivery := domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{
			DeliveryID:     "d-1",
			SourceAlertID:  "alert-1",
			ProbeID:        domain.LocalProbeID,
			NotificationID: notif.ID,
			EventKind:      domain.DeliveryEventStatusChange,
		},
		MonitorID:            1,
		AssignmentGeneration: 1,
		CheckStatus:          domain.StatusDown,
		Status:               domain.DeliveryStatusLeased,
		Attempt:              1,
		LeaseToken:           "token-1",
		LeaseUntil:           &until,
	}
	outbox.intents["d-1"] = &delivery

	err := consumer.ProcessOne(ctx, delivery)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(outbox.finishLogs) != 1 {
		t.Fatalf("finishLogs count = %d; want 1", len(outbox.finishLogs))
	}
	res := outbox.finishLogs[0]
	if res.Status != domain.DeliveryStatusFailed {
		t.Errorf("status = %q; want %q", res.Status, domain.DeliveryStatusFailed)
	}
	if res.ErrorCode != domain.ErrCodeAuthFailed {
		t.Errorf("error code = %q; want %q", res.ErrorCode, domain.ErrCodeAuthFailed)
	}
}

// T26: Provider accepts then probe crashes: stable intent identity; external duplicate window documented and observable.
func TestDeliveryConsumer_T26_ProviderAcceptsThenProbeCrashes(t *testing.T) {
	ctx := context.Background()
	outbox := newFakeDeliveryOutboxRepo()
	sender := &mockSender{}
	notifs := newFakeNotifRepo()

	notif := &domain.Notification{
		UserID: 1,
		Type:   "mock",
		Active: true,
	}
	_ = notifs.Create(ctx, notif)

	now := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	until := now.Add(5 * time.Minute)

	delivery := domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{
			DeliveryID:     "d-stable-1",
			SourceAlertID:  "alert-1",
			ProbeID:        domain.LocalProbeID,
			NotificationID: notif.ID,
			EventKind:      domain.DeliveryEventStatusChange,
			AvailableAt:    now,
		},
		MonitorID:            1,
		AssignmentGeneration: 1,
		CheckStatus:          domain.StatusDown,
		Status:               domain.DeliveryStatusLeased,
		Attempt:              1,
		LeaseToken:           "token-1",
		LeasedAt:             &now,
		LeaseUntil:           &until,
	}
	outbox.intents["d-stable-1"] = &delivery

	// Worker 1 claims and sends to provider, but crashes before FinishDelivery commits.
	_ = sender.Send(ctx, notif.Config, domain.AlertContext{MonitorID: 1})
	if sender.count() != 1 {
		t.Fatalf("sender count = %d; want 1", sender.count())
	}
	// The intent remains leased with stable ID "d-stable-1".
	curIntent, err := outbox.GetDeliveryIntent(ctx, domain.LocalProbeID, "d-stable-1")
	if err != nil || curIntent.Status != domain.DeliveryStatusLeased {
		t.Fatalf("intent status = %v; want leased", curIntent)
	}

	// Fast forward past lease expiry. Worker 2 starts up and reclaims the same delivery intent.
	consumer2 := NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig())
	consumer2.RegisterSender(sender)
	reclaimTime := until.Add(1 * time.Second)
	consumer2.now = func() time.Time { return reclaimTime }

	processed, err := consumer2.ProcessBatch(ctx, domain.LocalProbeID, nil)
	if err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	if processed != 1 {
		t.Fatalf("processed = %d; want 1", processed)
	}

	// Provider received second send (external duplicate window).
	if sender.count() != 2 {
		t.Errorf("sender count = %d; want 2 (duplicate delivery)", sender.count())
	}

	// Now intent is confirmed sent.
	finalIntent, _ := outbox.GetDeliveryIntent(ctx, domain.LocalProbeID, "d-stable-1")
	if finalIntent.Status != domain.DeliveryStatusSent {
		t.Errorf("final status = %q; want sent", finalIntent.Status)
	}
	if finalIntent.Attempt != 2 {
		t.Errorf("attempt = %d; want 2", finalIntent.Attempt)
	}
}

// channelLogSender needs 300 ms per alert. The channel "hanging" never answers.
type channelLogSender struct {
	mu    sync.Mutex
	start time.Time
	sent  map[string][]string // by channel: the alert and when its send began
}

func (s *channelLogSender) Type() string                  { return "mock" }
func (s *channelLogSender) Validate(map[string]any) error { return nil }
func (s *channelLogSender) Send(ctx context.Context, config map[string]any, alert domain.AlertContext) error {
	channel := config["name"].(string)
	s.mu.Lock()
	s.sent[channel] = append(s.sent[channel], fmt.Sprintf("%d at %s", alert.MonitorID, time.Since(s.start)))
	s.mu.Unlock()
	if channel == "hanging" {
		<-ctx.Done()
		return ctx.Err()
	}
	time.Sleep(300 * time.Millisecond)
	return nil
}

// sendLoop is a consumer with an empty queue and a few channels.
type sendLoop struct {
	*DeliveryOutboxConsumer
	queued   *fakeDeliveryOutboxRepo
	sender   *channelLogSender
	channels map[string]int64
}

func newSendLoop(t *testing.T, outbox ports.LocalDeliveryQueue, queued *fakeDeliveryOutboxRepo, channels ...string) *sendLoop {
	t.Helper()
	notifs := newFakeNotifRepo()
	l := &sendLoop{NewDeliveryOutboxConsumer(outbox, notifs, DefaultDeliveryConsumerConfig()), queued,
		&channelLogSender{start: time.Now(), sent: map[string][]string{}}, map[string]int64{}}
	l.RegisterSender(l.sender)
	for _, name := range channels {
		n := &domain.Notification{Name: name, Type: "mock", Active: true, Config: map[string]any{"name": name}}
		if err := notifs.Create(t.Context(), n); err != nil {
			t.Fatal(err)
		}
		l.channels[name] = n.ID
	}
	return l
}

func (l *sendLoop) queue(channel string, monitorID int64) {
	l.queued.mu.Lock()
	defer l.queued.mu.Unlock()
	id := fmt.Sprintf("%s-%03d", channel, monitorID)
	l.queued.intents[id] = &domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{DeliveryID: id, ProbeID: domain.LocalProbeID, NotificationID: l.channels[channel], EventKind: domain.DeliveryEventStatusChange, AvailableAt: time.Now()},
		MonitorID:      monitorID, AssignmentGeneration: 1, CheckStatus: domain.StatusDown, Status: domain.DeliveryStatusPending,
	}
}

// Many alerts can wait at once, for example when a whole site is down. None of
// them may be cut off or wait for a channel that is not its own.
func TestDeliveryConsumer_ChannelsDoNotWaitForEachOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outbox := newFakeDeliveryOutboxRepo()
		l := newSendLoop(t, outbox, outbox, "hanging", "busy")
		l.queue("hanging", 1)
		l.queue("hanging", 2)
		for monitorID := range int64(20) {
			l.queue("busy", monitorID+1)
		}
		go func() {
			time.Sleep(7500 * time.Millisecond)
			if waiting, err := outbox.GetDeliveryIntent(t.Context(), domain.LocalProbeID, "hanging-002"); err != nil || waiting.Status != domain.DeliveryStatusPending {
				t.Errorf("an alert is %+v while it waits for its channel: %v", waiting, err)
			}
			l.queue("busy", 21) // Only the hanging channel is in use now.
		}()

		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		processed, err := l.ProcessBatch(t.Context(), domain.LocalProbeID, ticker.C)
		if err != nil || processed != 23 {
			t.Fatalf("processed %d alerts, %v; want 23", processed, err)
		}
		want := map[string][]string{"hanging": {"1 at 0s", "2 at 10s"}}
		for n := range 20 {
			want["busy"] = append(want["busy"], fmt.Sprintf("%d at %s", n+1, time.Duration(n)*300*time.Millisecond))
		}
		want["busy"] = append(want["busy"], "21 at 8s")
		for channel := range want {
			if !slices.Equal(l.sender.sent[channel], want[channel]) {
				t.Errorf("channel %s got %q; want %q", channel, l.sender.sent[channel], want[channel])
			}
		}
		for id, intent := range outbox.intents {
			status := domain.DeliveryStatusSent
			if intent.NotificationID == l.channels["hanging"] {
				status = domain.DeliveryStatusRetrying
			}
			if intent.Status != status || intent.Attempt != 1 {
				t.Errorf("%s is %s after %d attempts; want %s after one", id, intent.Status, intent.Attempt, status)
			}
		}
	})
}

// The queue keeps finished alerts, so the look for the longest due one gets slower with
// every alert that was ever sent. A burst must not need one for each of its alerts.
func TestDeliveryConsumer_LooksForTheStartOnceASecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outbox := newFakeDeliveryOutboxRepo()
		l := newSendLoop(t, outbox, outbox, "busy", "other")
		for _, channel := range []string{"busy", "other"} {
			for monitorID := range int64(5) {
				l.queue(channel, monitorID+1)
				time.Sleep(time.Second)
			}
		}
		processed, err := l.ProcessBatch(t.Context(), domain.LocalProbeID, nil)
		if err != nil || processed != 10 || outbox.looks != 1 {
			t.Fatalf("processed %d alerts with %d looks, %v; want 10 with one", processed, outbox.looks, err)
		}

		// Older alerts can become free later, for example when the leases of a hub
		// process that has stopped end. The oldest is for a channel that is always busy.
		until := time.Now().Add(2500 * time.Millisecond)
		for _, channel := range []string{"busy", "other"} {
			l.queue(channel, 6)
			older := outbox.intents[channel+"-006"]
			older.Status, older.LeaseUntil = domain.DeliveryStatusLeased, &until
			time.Sleep(500 * time.Millisecond)
		}
		for monitorID := range int64(23) {
			l.queue("busy", monitorID+7)
		}
		outbox.looks = 0
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		processed, err = l.ProcessBatch(t.Context(), domain.LocalProbeID, ticker.C)
		if err != nil || processed != 25 || outbox.looks != 8 {
			t.Fatalf("processed %d alerts with %d looks in 7.2 seconds, %v; want 25 with 8", processed, outbox.looks, err)
		}
		// Their leases end after 14s, and the next tick is at 14.5s.
		for channel, want := range map[string]string{"other": "6 at 14.5s", "busy": "6 at 14.6s"} {
			if sent := l.sender.sent[channel]; !slices.Contains(sent, want) {
				t.Errorf("channel %s got %q; want %q", channel, sent, want)
			}
		}
	})
}

// A shutdown ends the running sends instead of waiting for the providers.
func TestDeliveryConsumer_StopsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outbox := newFakeDeliveryOutboxRepo()
		l := newSendLoop(t, outbox, outbox, "hanging")
		l.queue("hanging", 1)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if _, err := l.ProcessBatch(ctx, domain.LocalProbeID, nil); time.Since(l.sender.start) != 2*time.Second {
			t.Fatalf("stopped after %s: %v; want 2s", time.Since(l.sender.start), err)
		}
	})
}

// stuckOutbox does not answer the first claim and the first lookup.
type stuckOutbox struct {
	*fakeDeliveryOutboxRepo
	claimed, lookedUp atomic.Bool
}

func (r *stuckOutbox) ClaimNextDelivery(ctx context.Context, probeID string, at, since time.Time, lease time.Duration, busy []int64) (*domain.QueuedDelivery, error) {
	if !r.claimed.Swap(true) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.fakeDeliveryOutboxRepo.ClaimNextDelivery(ctx, probeID, at, since, lease, busy)
}

func (r *stuckOutbox) GetDeliveryIntent(ctx context.Context, probeID, id string) (*domain.QueuedDelivery, error) {
	if !r.lookedUp.Swap(true) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.fakeDeliveryOutboxRepo.GetDeliveryIntent(ctx, probeID, id)
}

func TestDeliveryConsumer_StuckDatabaseCallEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outbox := &stuckOutbox{fakeDeliveryOutboxRepo: newFakeDeliveryOutboxRepo()}
		l := newSendLoop(t, outbox, outbox.fakeDeliveryOutboxRepo, "busy", "other")
		l.queue("busy", 1)
		l.queue("busy", 2)
		if _, err := l.ProcessBatch(t.Context(), domain.LocalProbeID, nil); err == nil || time.Since(l.sender.start) != 5*time.Second {
			t.Fatalf("stuck claim ended after %s: %v; want 5s", time.Since(l.sender.start), err)
		}
		// The turn of the stuck alert ends after five seconds.
		go func() {
			time.Sleep(1500 * time.Millisecond)
			l.queue("other", 3)
		}()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		if _, err := l.ProcessBatch(t.Context(), domain.LocalProbeID, ticker.C); err != nil {
			t.Fatal(err)
		}
		if want := map[string][]string{"busy": {"2 at 35s"}, "other": {"3 at 10s"}}; !maps.EqualFunc(l.sender.sent, want, slices.Equal) {
			t.Fatalf("sent %q; want %q", l.sender.sent, want)
		}
		if first := outbox.intents["busy-001"]; first.Status != domain.DeliveryStatusLeased || time.Until(*first.LeaseUntil) <= 0 {
			t.Fatalf("the stuck alert is %+v; its lease has to outlast the try", first)
		}
	})
}

// savedSettings are applied only at a certain time.
type savedSettings struct {
	consumerTestActivationRepo
	applied time.Time
	err     error // until then
	looks   int   // before a claim
	config  domain.LocalProbeConfigDefinition
}

// settings links the monitors 1 to count to every channel.
func (l *sendLoop) settings(count int64) savedSettings {
	s := savedSettings{config: domain.LocalProbeConfigDefinition{Revision: 1},
		consumerTestActivationRepo: consumerTestActivationRepo{active: map[string]*domain.ProbeActiveConfig{domain.LocalProbeID: {Revision: 1}}}}
	for name, id := range l.channels {
		s.config.Notifications = append(s.config.Notifications, &domain.Notification{ID: id, Type: "mock", Active: true, Config: map[string]any{"name": name}})
	}
	for monitorID := range count {
		a := domain.ProbeConfigAssignment{Generation: 1, Monitor: &domain.Monitor{ID: monitorID + 1, Active: true}}
		for _, id := range l.channels {
			a.NotificationLinks = append(a.NotificationLinks, domain.MonitorNotification{MonitorID: monitorID + 1, NotificationID: id})
		}
		s.config.Assignments = append(s.config.Assignments, a)
	}
	return s
}

func (r *savedSettings) ReadAppliedLocal(ctx context.Context) (*domain.LocalProbeConfigDefinition, error) {
	r.looks++
	return r.ReadAppliedLocalDelivery(ctx, 0, 0)
}

func (r *savedSettings) ReadAppliedLocalDelivery(context.Context, int64, int64) (*domain.LocalProbeConfigDefinition, error) {
	if time.Now().Before(r.applied) {
		return nil, r.err
	}
	return &r.config, nil
}

func TestDeliveryConsumer_WaitsForSavedSettings(t *testing.T) {
	for _, tc := range []struct {
		name         string
		appliedAfter time.Duration
		err          error
		sent         []string
		tries        [2]int64 // of each alert
	}{
		{"applied", 0, ports.ErrSettingsNotApplied, []string{"1 at 0s", "2 at 300ms"}, [2]int64{1, 1}},
		{"applied later", 2500 * time.Millisecond, ports.ErrSettingsNotApplied, []string{"1 at 3s", "2 at 3.3s"}, [2]int64{1, 1}},
		// The first alert gave up. Its lease ends after a minute.
		{"applied after 20 seconds", 20 * time.Second, ports.ErrSettingsNotApplied, []string{"2 at 20s", "1 at 1m1s"}, [2]int64{2, 1}},
		{"applied after 10 minutes", 10 * time.Minute, ports.ErrSettingsNotApplied, []string{"1 at 10m0s", "2 at 10m0.3s"}, [2]int64{2, 1}},
		{"another conflict", time.Second, ports.ErrConflict, []string{"1 at 1m1s", "2 at 1m1.3s"}, [2]int64{2, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				outbox := newFakeDeliveryOutboxRepo()
				l := newSendLoop(t, outbox, outbox, "busy")
				l.queue("busy", 1)
				l.queue("busy", 2)
				settings := l.settings(2)
				settings.applied, settings.err = time.Now().Add(tc.appliedAfter), tc.err
				l.SetActivationRepository(&settings)
				for second := range 900 {
					time.Sleep(time.Until(l.sender.start.Add(time.Duration(second) * time.Second)))
					if _, err := l.ProcessBatch(t.Context(), domain.LocalProbeID, nil); err != nil {
						t.Fatal(err)
					}
				}
				tries := [2]int64{outbox.intents["busy-001"].Attempt, outbox.intents["busy-002"].Attempt}
				if !slices.Equal(l.sender.sent["busy"], tc.sent) || tries != tc.tries {
					t.Fatalf("sent %q after %d tries; want %q after %d", l.sender.sent["busy"], tries, tc.sent, tc.tries)
				}
				// A look costs a lot on a large hub. The last one finds the settings applied.
				if settings.looks > int(tc.appliedAfter/time.Second)+1 {
					t.Fatalf("%d looks at settings that were applied after %s", settings.looks, tc.appliedAfter)
				}
			})
		})
	}
}

// slowChecks needs 50 ms for each of the two checks before a send.
type slowChecks struct {
	savedSettings
	queued *fakeDeliveryOutboxRepo
}

func (c *slowChecks) ReadAppliedLocalDelivery(ctx context.Context, notificationID, revision int64) (*domain.LocalProbeConfigDefinition, error) {
	time.Sleep(50 * time.Millisecond)
	return c.savedSettings.ReadAppliedLocalDelivery(ctx, notificationID, revision)
}

func (c *slowChecks) AuthorizeLocalDelivery(ctx context.Context, claim domain.DeliveryClaim, _ domain.ProbeActiveConfig, _ time.Duration) (*domain.LocalProviderGrant, error) {
	time.Sleep(50 * time.Millisecond)
	delivery, err := c.queued.GetDeliveryIntent(ctx, claim.ProbeID, claim.DeliveryID)
	if err != nil {
		return nil, err
	}
	return &domain.LocalProviderGrant{AttemptID: claim.DeliveryID, Delivery: *delivery, Config: &c.config}, nil
}

func (*slowChecks) FinishSourceProviderAttempt(context.Context, string, domain.ProviderAttemptState) error {
	return nil
}

// Checks that overlap keep out every save that adds a row. And if other alerts came
// between the two checks of one, somebody who saves settings regularly could stop all.
func TestDeliveryConsumer_ChecksOneAlertAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outbox := newFakeDeliveryOutboxRepo()
		l := newSendLoop(t, outbox, outbox, "a", "b")
		checks := &slowChecks{l.settings(2), outbox}
		l.SetActivationRepository(checks)
		l.SetProviderAuthority(checks, checks)
		for monitorID := range int64(2) {
			l.queue("a", monitorID+1)
			l.queue("b", monitorID+1)
		}
		if processed, err := l.ProcessBatch(t.Context(), domain.LocalProbeID, nil); err != nil || processed != 4 {
			t.Fatalf("processed %d alerts, %v; want 4", processed, err)
		}
		// A send takes 300 ms. The checks for the other channel don't wait for it.
		var begun []string
		for _, sent := range l.sender.sent {
			for _, alert := range sent {
				begun = append(begun, strings.Fields(alert)[2])
			}
		}
		slices.Sort(begun)
		if want := []string{"100ms", "200ms", "500ms", "600ms"}; !slices.Equal(begun, want) {
			t.Fatalf("sends began at %q; want %q", begun, want)
		}
	})
}

// The atomic recorder owns availability lifecycle and escalation registration.
func TestDeliveryConsumer_DispatcherDoesNotDuplicateAtomicRecorder(t *testing.T) {
	ctx := context.Background()
	notifier := &fakeNotifier{}
	dispatcher := NewNotificationDispatcher(notifier, &consumerMaintenanceChecker{})
	dispatcher.SetOutboxDelivery(true) // outbox delivery enabled!
	dispatcher.SetAlertLifecycle(NewAlertService(newFakeAlertRepo()))

	escalationStarted := false
	escalationMock := &mockEscalationStarter{
		startFunc: func(_ context.Context, _ *domain.Alert, _ *domain.Monitor) error {
			escalationStarted = true
			return nil
		},
	}
	dispatcher.SetEscalationStarter(escalationMock)

	monitor := &domain.Monitor{ID: 1, Name: "Test Monitor"}
	hb := &domain.Heartbeat{
		MonitorID: 1,
		ProbeID:   domain.LocalProbeID,
		Status:    domain.StatusDown,
		Msg:       "Down",
	}

	// Dispatcher receives DOWN heartbeat.
	prev := domain.StatusUp
	dispatcher.OnHeartbeat(ctx, monitor, hb, &prev)

	// Step zero is NOT sent via legacy dispatcher.dispatch (outboxDelivery is true).
	if notifier.count() != 0 {
		t.Errorf("notifier called %d times via legacy dispatcher; want 0", notifier.count())
	}
	if escalationStarted {
		t.Error("dispatcher started a second escalation owner after the atomic recorder")
	}
}

type mockEscalationStarter struct {
	startFunc func(ctx context.Context, alert *domain.Alert, monitor *domain.Monitor) error
}

func (m *mockEscalationStarter) StartForAlert(ctx context.Context, alert *domain.Alert, monitor *domain.Monitor) error {
	if m.startFunc != nil {
		return m.startFunc(ctx, alert, monitor)
	}
	return nil
}
