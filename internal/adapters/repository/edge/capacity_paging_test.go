package edge

import (
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func capacityAssignment(enabled bool) (*domain.EdgeResolvedConfig, domain.EdgeResolvedAssignment) {
	monitor := &domain.Monitor{ID: 17, Name: "db", Type: "database", Active: true, Interval: 60, Config: map[string]any{"check_storage": enabled}}
	links := []domain.MonitorNotification{{MonitorID: 17, NotificationID: 10}}
	a := domain.EdgeResolvedAssignment{Monitor: monitor, Generation: 1, EffectiveOwner: "ops", NotificationLinks: links}
	c := &domain.EdgeResolvedConfig{
		Metadata:    domain.ProbeConfigMetadata{ProbeConfigTarget: domain.ProbeConfigTarget{HubID: testHubID, ProbeID: testIdentity().ProbeID}, Revision: 1},
		Assignments: []domain.EdgeResolvedAssignment{a},
		Maintenance: map[int64]*domain.MaintenanceWindow{},
		Channels: map[int64]domain.EdgeResolvedChannel{
			10: {Notification: &domain.Notification{ID: 10, Type: "webhook", Active: true}, Version: 1},
		},
	}
	return c, a
}

func capacityResult(state domain.ConditionState, percent float64) ports.CheckResult {
	threshold, limit := 80.0, 100.0
	used := percent
	return ports.CheckResult{
		Status: domain.StatusUp, LatencyMs: 5, DurationMs: 7, Message: "select 1",
		Conditions: []domain.ConditionObservation{{
			Kind: domain.MonitorConditionStorage, State: state, Used: &used, Limit: &limit, Percent: &percent, Threshold: &threshold,
			Unit: "bytes", Resource: "Database size", Scope: "database", Source: "fixed engine query", Message: "sampled",
		}},
	}
}

func TestEdgeCapacityPagingLifecycle(t *testing.T) {
	s, dir := testStore(t)
	s.telemetry = probe.EdgeTelemetryEncoder{}
	enroll(t, s)
	if err := s.ActivateConfig(t.Context(), protectedConfig(t, 1)); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond)
	stage := "setup"
	record := func(svcStore *Store, config *domain.EdgeResolvedConfig, assignment domain.EdgeResolvedAssignment, result ports.CheckResult, when time.Time) {
		t.Helper()
		if _, err := services.NewEdgeRecordingService(svcStore, svcStore, nil).Record(ctx, config, assignment, result, when); err != nil {
			t.Fatal(stage, err)
		}
	}
	warning := domain.ConditionStateWarning
	errorState := domain.ConditionStateError
	ok := domain.ConditionStateOK

	c, a := capacityAssignment(true)

	// First sample: unconfirmed, no page.
	stage = "first"
	record(s, c, a, capacityResult(warning, 84), at)
	evidence, err := s.ReadEdgeEvidence(ctx, 17, 1)
	if err != nil || len(evidence.Conditions) != 1 || evidence.Conditions[0].EffectiveState != nil || evidence.Conditions[0].Alert != nil {
		t.Fatalf("first sample paged or lost state: %+v %v", evidence.Conditions, err)
	}
	if got := telemetryKinds(t, s); len(got) != 1 || got[0] != "observation" {
		t.Fatalf("unconfirmed sample emitted events: %v", got)
	}

	// Second sample confirms and pages: observation, then the capacity incident,
	// then the promotion transition referencing it.
	stage = "confirm"
	record(s, c, a, capacityResult(warning, 85), at.Add(time.Minute))
	if got := telemetryKinds(t, s); len(got) != 4 || got[1] != "observation" || got[2] != "alert.transition" || got[3] != "condition.transition" {
		t.Fatalf("paging events out of order: %v", got)
	}
	evidence, err = s.ReadEdgeEvidence(ctx, 17, 1)
	if err != nil || evidence.Conditions[0].Alert == nil || evidence.Conditions[0].Alert.Status != domain.AlertStatusFiring ||
		evidence.Conditions[0].Alert.ConditionKind != domain.MonitorConditionStorage || evidence.Conditions[0].DeliveredState != warning {
		t.Fatalf("open incident or cursor missing: %+v %v", evidence.Conditions[0], err)
	}
	if evidence.Conditions[0].AlertSourceID != evidence.Conditions[0].Alert.SourceAlertID {
		t.Fatal("cursor lost its open incident", evidence.Conditions[0])
	}
	var intents int
	if err := s.db.NewRaw("SELECT COUNT(*) FROM edge_delivery_outbox WHERE event_kind = 'capacity_condition'").Scan(ctx, &intents); err != nil || intents != 1 {
		t.Fatal("capacity page not queued", intents, err)
	}
	var contentJSON string
	if err := s.db.NewRaw("SELECT condition_json FROM edge_delivery_outbox WHERE event_kind = 'capacity_condition'").Scan(ctx, &contentJSON); err != nil {
		t.Fatal(err)
	}
	if content := unmarshalConditionContent(contentJSON); content == nil || content.State != warning || content.PreviousState != ok {
		t.Fatalf("immutable snapshot lost: %+v", content)
	}

	// A state change re-pages only after its own two-sample confirmation and
	// restates the same incident identity.
	firstID := evidence.Conditions[0].Alert.SourceAlertID
	stage = "restate"
	record(s, c, a, capacityResult(errorState, 95), at.Add(2*time.Minute))
	stage = "restate-confirm"
	record(s, c, a, capacityResult(errorState, 96), at.Add(3*time.Minute))
	evidence, err = s.ReadEdgeEvidence(ctx, 17, 1)
	if err != nil || evidence.Conditions[0].Alert == nil || evidence.Conditions[0].Alert.SourceAlertID != firstID ||
		evidence.Conditions[0].Alert.TransitionVersion != 2 || evidence.Conditions[0].DeliveredState != errorState {
		t.Fatalf("restate broke the incident identity: %+v %v", evidence.Conditions[0], err)
	}

	// Recovery resolves and pages once, again after two confirmed samples. A
	// restart in between keeps everything.
	reopened := certStoreReopen(t, dir)
	stage = "recovery"
	record(reopened, c, a, capacityResult(ok, 10), at.Add(4*time.Minute))
	stage = "recovery-confirm"
	record(reopened, c, a, capacityResult(ok, 9), at.Add(5*time.Minute))
	evidence, err = reopened.ReadEdgeEvidence(ctx, 17, 1)
	if err != nil || evidence.Conditions[0].Alert != nil || evidence.Conditions[0].AlertSourceID != "" || evidence.Conditions[0].DeliveredState != ok {
		t.Fatalf("recovery left an open incident: %+v %v", evidence.Conditions[0], err)
	}
	if err := reopened.db.NewRaw("SELECT COUNT(*) FROM edge_alerts WHERE subject_kind = 'capacity' AND status = 'resolved'").Scan(ctx, &intents); err != nil || intents != 1 {
		t.Fatal("capacity incident not resolved", intents, err)
	}
	if err := reopened.db.NewRaw("SELECT COUNT(*) FROM edge_delivery_outbox WHERE event_kind = 'capacity_condition'").Scan(ctx, &intents); err != nil || intents != 3 {
		t.Fatal("page history wrong", intents, err)
	}

	// A new breach opens a new identity; disabling the check closes it
	// administratively with no provider work and retires the row.
	stage = "rebreach1"
	record(reopened, c, a, capacityResult(warning, 90), at.Add(6*time.Minute))
	stage = "rebreach2"
	record(reopened, c, a, capacityResult(warning, 91), at.Add(7*time.Minute))
	evidence, err = reopened.ReadEdgeEvidence(ctx, 17, 1)
	if err != nil || evidence.Conditions[0].Alert == nil || evidence.Conditions[0].Alert.SourceAlertID == firstID {
		t.Fatalf("new breach reused a retired identity: %+v %v", evidence.Conditions[0], err)
	}
	disabled, disabledAssignment := capacityAssignment(false)
	stage = "disable"
	record(reopened, disabled, disabledAssignment, ports.CheckResult{Status: domain.StatusUp, Message: "select 1"}, at.Add(8*time.Minute))
	evidence, err = reopened.ReadEdgeEvidence(ctx, 17, 1)
	if err != nil || len(evidence.Conditions) != 0 {
		t.Fatalf("disabled check kept its row: %+v %v", evidence, err)
	}
	if err := reopened.db.NewRaw("SELECT COUNT(*) FROM edge_alerts WHERE subject_kind = 'capacity' AND status = 'firing'").Scan(ctx, &intents); err != nil || intents != 0 {
		t.Fatal("administrative close left a firing incident", intents, err)
	}
	if err := reopened.db.NewRaw("SELECT COUNT(*) FROM edge_delivery_outbox WHERE event_kind = 'capacity_condition'").Scan(ctx, &intents); err != nil || intents != 4 {
		t.Fatal("removal invented provider work", intents, err)
	}
	var transitions int
	if err := reopened.db.NewRaw("SELECT COUNT(*) FROM edge_alerts WHERE subject_kind = 'capacity'").Scan(ctx, &transitions); err != nil || transitions != 2 {
		t.Fatal("incident identities wrong", transitions, err)
	}
}

// A confirmed capacity alert stays due while no channel is active and during a
// maintenance window. The hub still learns about every change of an open problem.
func TestEdgeCapacityAlertWaitsUntilItCanBeSent(t *testing.T) {
	for _, off := range []struct {
		name string
		edit func(*probe.ConfigSnapshot)
	}{
		{"disabled", func(s *probe.ConfigSnapshot) { s.NotificationChannels[0].Active = false }},
		{"unlinked", func(s *probe.ConfigSnapshot) {
			s.Assignments[0].NotificationIDs, s.Assignments[0].NotificationLinks = []int64{}, []probe.ConfigNotificationLink{}
		}},
	} {
		for _, tc := range []struct {
			name, steps, sent string
			events            int // incident changes reported to the hub
		}{
			{"turned on later", "off warning warning on warning warning", "warning", 1},
			{"state changed first", "off warning error on error error", "error", 2},
			{"recovered first", "off warning ok on ok", "", 2},
			{"recovery after a late alert", "off warning on warning ok", "warning ok", 2},
			{"turned off after an alert", "warning off error on error ok", "warning error ok", 3},
			{"turned off and recovered", "warning off ok on ok warning", "warning warning", 3},
			{"dropped before two changes", "fail warning off error warning on warning warning", "warning", 3},
			{"only the second alert dropped", "warning fail error off on error error", "warning error", 2},
			{"turned on during the recovery", "off warning ok1 on ok1", "", 2},
			{"repaired before it was turned on", "off warning on ok1 ok1", "", 2},
			{"dropped, then repaired", "fail warning off on ok1 ok1", "ok", 2},
			{"back at the state it was told", "warning off error warning on warning", "warning", 3},
			{"changed in a window without a channel", "off warning window error clear on error", "error", 2},
			{"changed in a window", "warning window error clear error", "warning error", 2},
			{"recovered in a window", "warning window ok clear ok", "warning ok", 2},
		} {
			t.Run(off.name+"/"+tc.name, func(t *testing.T) {
				h := newQueuedAlertHarness(t)
				config := h.apply(func(s *probe.ConfigSnapshot) { queuedDatabase(s) })
				on := h.snapshot
				at, checks := time.Now().UTC(), 0
				percent := map[string]float64{"ok": 10, "warning": 84, "error": 97}
				for _, step := range strings.Fields(tc.steps) {
					switch step {
					case "fail":
						h.sender.failOnce = true
					case "off":
						config = h.apply(off.edit)
					case "window", "clear":
						config = h.window(step == "window")
					case "on":
						config = h.apply(func(s *probe.ConfigSnapshot) {
							s.NotificationChannels[0].Active = true
							s.Assignments[0].NotificationIDs, s.Assignments[0].NotificationLinks = on.Assignments[0].NotificationIDs, on.Assignments[0].NotificationLinks
						})
					default:
						samples := 2 // a changed state counts from its second sample
						state, single := strings.CutSuffix(step, "1")
						if single {
							samples = 1
						}
						for range samples {
							h.recordResult(config, capacityResult(domain.ConditionState(state), percent[state]), at.Add(time.Duration(checks)*time.Second))
							checks++
						}
					}
					h.deliver(h.configs)
				}
				sent := make([]string, 0, len(h.sender.alerts))
				for _, alert := range h.sender.alerts {
					sent = append(sent, string(alert.ConditionState))
				}
				if got := strings.Join(sent, " "); got != tc.sent {
					t.Errorf("sent %q; want %q", got, tc.sent)
				}
				if got := certCount(t, h.store, "SELECT COUNT(*) FROM edge_telemetry_outbox WHERE kind = 'alert.transition'"); got != tc.events {
					t.Errorf("%d incident changes reported to the hub; want %d", got, tc.events)
				}
				// Nothing is queued only to be dropped: just a failed first call leaves an
				// alert waiting here.
				if got := certCount(t, h.store, "SELECT COUNT(*) FROM edge_delivery_outbox WHERE status = 'superseded'"); got != strings.Count(tc.steps, "fail") {
					t.Errorf("%d alerts dropped; want %d", got, strings.Count(tc.steps, "fail"))
				}
			})
		}
	}
}
