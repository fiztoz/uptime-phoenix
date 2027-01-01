package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type edgeSourceFake struct {
	i       domain.EdgeIdentity
	e       domain.EdgeMonitorEvidence
	records []domain.EdgeCheckRecord
	fail    error
}

func (f *edgeSourceFake) ReadIdentity(context.Context) (domain.EdgeIdentity, error) { return f.i, nil }
func (*edgeSourceFake) AcceptConnectionGeneration(context.Context, string, int64) error {
	return errors.New("unexpected session mutation")
}
func (f *edgeSourceFake) ReadEdgeEvidence(context.Context, int64, int64) (domain.EdgeMonitorEvidence, error) {
	return f.e, nil
}
func (f *edgeSourceFake) ListDueEscalations(context.Context, time.Time, int) ([]domain.RegionalIncident, error) {
	return nil, nil
}
func (f *edgeSourceFake) CommitEscalationAdvance(context.Context, int64, domain.RegionalIncident, []domain.DeliveryIntent, string, time.Time) error {
	return errors.New("unexpected escalation advance")
}
func (f *edgeSourceFake) CommitEdgeCheck(_ context.Context, r domain.EdgeCheckRecord) (domain.RegionalObservation, error) {
	if f.fail != nil {
		return domain.RegionalObservation{}, f.fail
	}
	f.records = append(f.records, r)
	o := r.Observation
	o.Seq = int64(len(f.records))
	f.e.State = &domain.RegionalState{Seq: o.Seq, Status: o.Status, DownCount: o.DownCount}
	if r.Incident != nil {
		f.e.Incident = r.Incident
	}
	if len(r.DeliveryIntents) > 0 {
		at := o.ObservedAt
		f.e.LastEnqueuedAt = &at
	}
	return o, nil
}
func edgeServiceFixture() (*edgeSourceFake, *domain.EdgeResolvedConfig, domain.EdgeResolvedAssignment) {
	f := &edgeSourceFake{i: domain.EdgeIdentity{HubID: "hub", ProbeID: "probe", StreamID: "stream", ConfigRevision: 3}}
	a := domain.EdgeResolvedAssignment{Monitor: &domain.Monitor{ID: 1, Active: true, Type: "http", MaxRetries: 1, ResendInterval: 1}, Generation: 2, NotificationLinks: []domain.MonitorNotification{{MonitorID: 1, NotificationID: 7}}}
	c := &domain.EdgeResolvedConfig{Metadata: domain.ProbeConfigMetadata{ProbeConfigTarget: domain.ProbeConfigTarget{HubID: "hub", ProbeID: "probe"}, Revision: 3}, Assignments: []domain.EdgeResolvedAssignment{a}, Channels: map[int64]domain.EdgeResolvedChannel{7: {Notification: &domain.Notification{ID: 7, Active: true}, Version: 3}}, Maintenance: map[int64]*domain.MaintenanceWindow{}}
	return f, c, a
}
func TestEdgeRecordingArmsAndCancelsEscalation(t *testing.T) {
	f, c, a := edgeServiceFixture()
	policyID := int64(30)
	a.Monitor.MaxRetries = 0
	a.EscalationPolicyID = &policyID
	c.Assignments[0] = a
	c.Policies = map[int64]*domain.EscalationPolicy{30: {ID: 30, Enabled: true, Steps: []domain.EscalationStep{{StepOrder: 1, WaitMinutes: 5, NotificationIDs: []int64{8}}}}}
	svc := NewEdgeRecordingService(f, f, nil)
	at := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	down := ports.CheckResult{Status: domain.StatusDown, Message: "down"}
	if _, err := svc.Record(t.Context(), c, a, down, at); err != nil {
		t.Fatal(err)
	}
	opened := f.records[0].Incident
	if opened == nil || opened.EscalationStatus != domain.EscalationStatePending || opened.EscalationPolicyID != 30 || opened.EscalationNextStep == nil || *opened.EscalationNextStep != 1 || !opened.EscalationNextRunAt.Equal(at.Add(5*time.Minute)) {
		t.Fatalf("ladder not armed: %+v", opened)
	}
	if len(f.records[0].DeliveryIntents) != 1 || f.records[0].DeliveryIntents[0].EscalationStep != 0 {
		t.Fatal("step zero was claimed by the policy")
	}
	f.e.Incident = opened
	f.e.State = &domain.RegionalState{Seq: 1, Status: domain.StatusDown, DownCount: 1}
	if _, err := svc.Record(t.Context(), c, a, ports.CheckResult{Status: domain.StatusUp, Message: "up"}, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	resolved := f.records[1].Incident
	if resolved == nil || resolved.Status != domain.AlertStatusResolved || resolved.EscalationStatus != domain.EscalationStateCanceled || resolved.EscalationNextStep != nil || resolved.EscalationPolicyID != 30 {
		t.Fatalf("recovery left the ladder running: %+v", resolved)
	}
}

func TestEdgeRecordingRetryIncidentResendAndRecovery(t *testing.T) {
	f, c, a := edgeServiceFixture()
	svc := NewEdgeRecordingService(f, f, nil)
	at := time.Date(2026, 9, 20, 12, 0, 0, 0, time.FixedZone("local", 7*3600))
	record := func(status domain.Status, after time.Duration) domain.RegionalObservation {
		t.Helper()
		o, err := svc.Record(t.Context(), c, a, ports.CheckResult{Status: status, Message: "safe diagnostic"}, at.Add(after))
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	if o := record(domain.StatusDown, 0); o.Status != domain.StatusPending || len(f.records[0].DeliveryIntents) != 0 || f.e.Incident != nil {
		t.Fatal("unconfirmed failure paged")
	}
	if o := record(domain.StatusDown, time.Second); o.Status != domain.StatusDown || len(f.records[1].DeliveryIntents) != 1 || f.e.Incident == nil {
		t.Fatal("confirmed failure lost work")
	}
	id := f.e.Incident.SourceAlertID
	record(domain.StatusDown, 30*time.Second)
	if len(f.records[2].DeliveryIntents) != 0 || f.records[2].Incident != nil {
		t.Fatal("resend bypassed throttle")
	}
	record(domain.StatusDown, 61*time.Second)
	if len(f.records[3].DeliveryIntents) != 1 || f.records[3].Incident != nil || f.records[3].DeliveryIntents[0].SourceAlertID != id {
		t.Fatal("resend changed lifecycle")
	}
	record(domain.StatusUp, 62*time.Second)
	if len(f.records[4].DeliveryIntents) != 1 || f.e.Incident.SourceAlertID != id || f.e.Incident.Status != domain.AlertStatusResolved || f.e.Incident.TransitionVersion != 2 {
		t.Fatal("recovery lost lifecycle")
	}
	for _, r := range f.records {
		if r.Observation.ObservedAt.Location() != time.UTC || r.Observation.ReceivedAt.Location() != time.UTC {
			t.Fatal("non UTC source boundary")
		}
	}
	record(domain.StatusUp, 63*time.Second)
	if len(f.records[5].DeliveryIntents) != 0 || f.records[5].Incident != nil {
		t.Fatal("duplicate recovery")
	}
}

// New settings can raise the retries of a monitor that is already down.
func TestEdgeRecordingMoreRetriesKeepTheOutage(t *testing.T) {
	f, c, a := edgeServiceFixture()
	svc := NewEdgeRecordingService(f, f, nil)
	at := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	for n, want := range []domain.Status{domain.StatusPending, domain.StatusDown, domain.StatusDown, domain.StatusDown} {
		if n == 2 {
			a.Monitor.MaxRetries = 9
		}
		o, err := svc.Record(t.Context(), c, a, ports.CheckResult{Status: domain.StatusDown}, at.Add(time.Duration(n)*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if o.Status != want || o.DownCount != n+1 || o.Important != (n < 2) {
			t.Fatalf("check %d: %+v; want %v", n+1, o, want)
		}
	}
	if sent := len(f.records[2].DeliveryIntents) + len(f.records[3].DeliveryIntents); sent != 0 {
		t.Fatalf("%d more alerts for the same outage", sent)
	}
}

func TestEdgeRecordingRedactsURLCredentialsFromMessage(t *testing.T) {
	f, c, a := edgeServiceFixture()
	target := "wss://example.com/socket?token=query-secret#fragment-secret"
	a.Monitor.Config = map[string]any{"url": target}
	c.Assignments[0] = a
	svc := NewEdgeRecordingService(f, f, nil)

	observation, err := svc.Record(t.Context(), c, a, ports.CheckResult{
		Status: domain.StatusUp, Message: "websocket handshake succeeded: " + target,
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	if strings.Contains(observation.Message, "query-secret") || strings.Contains(observation.Message, "fragment-secret") {
		t.Fatalf("edge observation leaked URL credentials: %q", observation.Message)
	}
	if !strings.Contains(observation.Message, domain.SecretConfigPlaceholder) {
		t.Fatalf("edge observation did not retain a masked diagnostic: %q", observation.Message)
	}
}

func TestEdgeRecordingMaintenanceAndAuthority(t *testing.T) {
	f, c, a := edgeServiceFixture()
	svc := NewEdgeRecordingService(f, f, nil)
	at := time.Now().UTC()
	a.MaintenanceIDs = []int64{9}
	c.Maintenance[9] = &domain.MaintenanceWindow{ID: 9, Active: true, Strategy: "single", StartDate: at.Add(-time.Minute), EndDate: at.Add(time.Minute)}
	o, err := svc.Record(t.Context(), c, a, ports.CheckResult{Status: domain.StatusDown}, at)
	if err != nil || o.Status != domain.StatusMaintenance || f.e.Incident != nil || len(f.records[0].DeliveryIntents) != 0 {
		t.Fatalf("maintenance paged: %+v %v", o, err)
	}
	f.i.ConfigRevision++
	if _, err := svc.Record(t.Context(), c, a, ports.CheckResult{Status: domain.StatusDown}, at); !errors.Is(err, ports.ErrConflict) || len(f.records) != 1 {
		t.Fatal("stale config wrote")
	}
	f.i.ConfigRevision--
	f.fail = ports.ErrStaleLocalState
	if _, err := svc.Record(t.Context(), c, a, ports.CheckResult{Status: domain.StatusDown}, at); !errors.Is(err, ports.ErrStaleLocalState) {
		t.Fatal("exhausted CAS reported success")
	}
	c.Maintenance[9].Strategy = "cron"
	if _, err := EdgeMaintenanceActive(c, a, nil, at); err == nil {
		t.Fatal("missing cron evaluator silently skipped maintenance")
	}
}

// A check that was skipped for a maintenance window says nothing about the monitor.
func TestEdgeRecordingSkippedCheckNeedsItsWindow(t *testing.T) {
	f, c, a := edgeServiceFixture()
	svc := NewEdgeRecordingService(f, f, nil)
	at := time.Now().UTC()
	skipped := ports.CheckResult{Status: domain.StatusMaintenance}
	if _, err := svc.Record(t.Context(), c, a, skipped, at); !errors.Is(err, ports.ErrConflict) || len(f.records) != 0 {
		t.Fatalf("stored a check that never ran: %+v, error %v", f.records, err)
	}
	a.MaintenanceIDs = []int64{9}
	c.Maintenance[9] = &domain.MaintenanceWindow{ID: 9, Active: true, Strategy: "single", StartDate: at.Add(-time.Minute), EndDate: at.Add(time.Minute)}
	o, err := svc.Record(t.Context(), c, a, skipped, at)
	if err != nil || o.Status != domain.StatusMaintenance || len(f.records) != 1 {
		t.Fatalf("skipped check: %+v, error %v", o, err)
	}
}

func TestEdgeRecordingEnqueuesUnsentInitialDownAfterHoldRelease(t *testing.T) {
	f, c, a := edgeServiceFixture()
	a.Monitor.MaxRetries = 0
	a.Monitor.ResendInterval = 0
	c.Assignments[0] = a
	svc := NewEdgeRecordingService(f, f, nil)
	at := time.Date(2026, 9, 25, 13, 0, 0, 0, time.UTC)

	// Simulate first DOWN committed while aggregate source hold was active:
	// incident opened in firing state, but LastEnqueuedAt stayed nil because the
	// hold suppressed the initial DOWN delivery intent (#220).
	if _, err := svc.Record(t.Context(), c, a, ports.CheckResult{Status: domain.StatusDown, Message: "down under hold"}, at); err != nil {
		t.Fatal(err)
	}
	f.e.LastEnqueuedAt = nil

	// Next DOWN after the hold is released must enqueue the initial DOWN intent
	// even when ResendInterval is 0.
	if _, err := svc.Record(t.Context(), c, a, ports.CheckResult{Status: domain.StatusDown, Message: "still down after resume"}, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(f.records[1].DeliveryIntents) != 1 || f.records[1].DeliveryIntents[0].SourceAlertID != f.e.Incident.SourceAlertID {
		t.Fatalf("post-release DOWN did not enqueue initial intent: %+v", f.records[1].DeliveryIntents)
	}

	// Subsequent DOWN with ResendInterval == 0 must not duplicate the page.
	if _, err := svc.Record(t.Context(), c, a, ports.CheckResult{Status: domain.StatusDown, Message: "still down"}, at.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(f.records[2].DeliveryIntents) != 0 {
		t.Fatalf("subsequent DOWN with ResendInterval=0 duplicated intent: %+v", f.records[2].DeliveryIntents)
	}
}
