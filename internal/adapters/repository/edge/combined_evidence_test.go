package edge

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// The tests in this file record checks that carry more than one kind of
// evidence. An error in one part used to discard the whole check, and because
// the next check starts from the same stored state, it failed the same way.

func asFailed(result ports.CheckResult) ports.CheckResult {
	result.Status = domain.StatusDown
	return result
}

// sent lists every delivered alert as "kind status", sorted: alerts queued by
// one check have no order between them.
func (h *queuedAlertHarness) sent() []string {
	out := make([]string, 0, len(h.sender.alerts))
	for _, alert := range h.sender.alerts {
		out = append(out, alert.EventKind+" "+alert.Status.String())
	}
	slices.Sort(out)
	return out
}

func (h *queuedAlertHarness) expectState(status domain.Status, downCount int) {
	h.t.Helper()
	var row struct{ Status, DownCount int }
	if err := h.store.db.NewRaw("SELECT status, down_count FROM edge_regional_state WHERE monitor_id = ?", queuedAlertMonitor).Scan(h.t.Context(), &row); err != nil {
		h.t.Fatal(err)
	}
	if row.Status != int(status) || row.DownCount != downCount {
		h.t.Fatalf("recorded state %d with %d failures; want %d with %d", row.Status, row.DownCount, status, downCount)
	}
}

func (h *queuedAlertHarness) expectSent(want ...string) {
	h.t.Helper()
	h.deliver(h.configs)
	if got := h.sent(); !slices.Equal(got, want) {
		h.t.Fatalf("sent %q; want %q", got, want)
	}
}

// A failing HTTPS site still presents its certificate.
func TestEdgeFailingSiteWithExpiringCertificate(t *testing.T) {
	const outage, certificate, recovery = "status_change DOWN", "certificate_expiry UP", "status_change UP"
	at := time.Now().UTC()
	healthy := certResult(5, at.Add(5*24*time.Hour).Truncate(time.Second))
	start := func(t *testing.T, retries int32) (*queuedAlertHarness, func(ports.CheckResult)) {
		h := newQueuedAlertHarness(t)
		config := h.apply(func(s *probe.ConfigSnapshot) {
			s.Assignments[0].Monitor.CertExpiryNotify, s.Assignments[0].Monitor.MaxRetries = true, retries
		})
		checks := 0
		return h, func(result ports.CheckResult) {
			h.recordResult(config, result, at.Add(time.Duration(checks)*time.Second))
			checks++
		}
	}

	t.Run("retries run out", func(t *testing.T) {
		h, check := start(t, 2)
		check(asFailed(healthy))
		h.expectState(domain.StatusPending, 1)
		check(asFailed(healthy))
		h.expectState(domain.StatusPending, 2)
		h.expectSent()
		check(asFailed(healthy))
		h.expectState(domain.StatusDown, 3)
		h.expectSent(certificate, outage)
		check(healthy)
		h.expectSent(certificate, outage, recovery)
	})
	t.Run("recovers while retrying", func(t *testing.T) {
		h, check := start(t, 2)
		check(asFailed(healthy))
		check(healthy)
		h.expectState(domain.StatusUp, 0)
		h.expectSent(certificate)
	})
	t.Run("recovers before the alerts are sent", func(t *testing.T) {
		h, check := start(t, 0)
		check(asFailed(healthy))
		check(healthy)
		h.expectSent(certificate, "incident_summary UP")
	})
}

func bothCapacityChecks(state domain.ConditionState, percent float64) ports.CheckResult {
	result := capacityResult(state, percent)
	sessions := result.Conditions[0]
	sessions.Kind, sessions.Resource, sessions.Unit = domain.MonitorConditionSessionPool, "Session pool", "connections"
	result.Conditions = append(result.Conditions, sessions)
	return result
}

// A missing privilege or an overloaded server usually affects both capacity
// checks of a database at the same moment.
func TestEdgeBothCapacityChecksChangeTogether(t *testing.T) {
	s, _ := testStore(t)
	s.telemetry = probe.EdgeTelemetryEncoder{}
	enroll(t, s)
	if err := s.ActivateConfig(t.Context(), protectedConfig(t, 1)); err != nil {
		t.Fatal(err)
	}
	c, a := capacityAssignment(true)
	a.Monitor.Config["check_session_pool"] = true
	at := time.Now().UTC()
	var want []string
	record := func(result ports.CheckResult, events ...string) {
		t.Helper()
		at = at.Add(time.Second)
		if _, err := services.NewEdgeRecordingService(s, s, nil).Record(t.Context(), c, a, result, at); err != nil {
			t.Fatalf("record after %d events: %v", len(want), err)
		}
		want = append(append(want, "observation"), events...)
		if got := telemetryKinds(t, s); !slices.Equal(got, want) {
			t.Fatalf("events %q; want %q", got, want)
		}
		// The hub accepts only an unbroken sequence that ends at the last one.
		if last := certCount(t, s, "SELECT MAX(seq) FROM edge_telemetry_outbox"); last != len(want) || last != certCount(t, s, "SELECT last_created_seq FROM edge_identity") {
			t.Fatalf("%d events end at sequence %d", len(want), last)
		}
	}
	changed := []string{"alert.transition", "condition.transition", "alert.transition", "condition.transition"}
	record(bothCapacityChecks(domain.ConditionStateError, 95))
	record(bothCapacityChecks(domain.ConditionStateError, 95), changed...)
	record(bothCapacityChecks(domain.ConditionStateOK, 10))
	record(bothCapacityChecks(domain.ConditionStateOK, 10), changed...)
	if queued := certCount(t, s, "SELECT COUNT(*) FROM edge_delivery_outbox WHERE event_kind = 'capacity_condition'"); queued != 4 {
		t.Fatalf("%d alerts queued; want a warning and a recovery for each check", queued)
	}

	record(bothCapacityChecks(domain.ConditionStateWarning, 85))
	record(bothCapacityChecks(domain.ConditionStateWarning, 85), changed...)
	a.Monitor.Config["check_storage"], a.Monitor.Config["check_session_pool"] = false, false
	record(ports.CheckResult{Status: domain.StatusUp}, "alert.transition", "alert.transition")
	if open := certCount(t, s, "SELECT (SELECT COUNT(*) FROM edge_condition_state) + (SELECT COUNT(*) FROM edge_alerts WHERE status <> 'resolved')"); open != 0 {
		t.Fatalf("%d capacity rows or incidents left after both checks were turned off", open)
	}
}

func queuedDatabase(s *probe.ConfigSnapshot) *probe.ConfigMonitor {
	first := &s.Assignments[0]
	first.RequiredCapabilities = []string{"checker.database.v1"}
	first.Monitor.Type, first.Monitor.AcceptedStatusCodes = "database", []string{}
	first.Monitor.Config = json.RawMessage(`{"engine":"postgres","connection_string":"postgres://db.example.test/app","check_storage":true}`)
	return &first.Monitor
}

// An open capacity alert can change after the hub has published other settings,
// for example when the operator answers it by raising the storage limit.
func TestEdgeCapacityAlertChangesAfterSettingsSave(t *testing.T) {
	h := newQueuedAlertHarness(t)
	at, checks := time.Now().UTC(), 0
	check := func(config *domain.EdgeResolvedConfig, state domain.ConditionState, percent float64) {
		for range 2 { // a changed state counts from its second sample
			h.recordResult(config, capacityResult(state, percent), at.Add(time.Duration(checks)*time.Second))
			checks++
		}
	}
	const alert = "capacity_condition UP"
	check(h.apply(func(s *probe.ConfigSnapshot) { queuedDatabase(s) }), domain.ConditionStateError, 95)
	h.expectSent(alert)
	saved := h.apply(nil)
	check(saved, domain.ConditionStateWarning, 85)
	h.expectSent(alert, alert)
	var incident struct {
		Status                            string
		TransitionVersion, ConfigRevision int64
	}
	if err := h.store.db.NewRaw("SELECT status, transition_version, config_revision FROM edge_alerts").Scan(t.Context(), &incident); err != nil {
		t.Fatal(err)
	}
	if incident.Status != domain.AlertStatusFiring || incident.TransitionVersion != 2 || incident.ConfigRevision != saved.Metadata.Revision {
		t.Fatalf("the open incident was not updated under revision %d: %+v", saved.Metadata.Revision, incident)
	}
	check(h.apply(nil), domain.ConditionStateOK, 10)
	h.expectSent(alert, alert, alert)
}

// Upside-down mode reports a reachable database as failed, with measurements.
func TestEdgeUpsideDownDatabaseWithCapacityWarning(t *testing.T) {
	h := newQueuedAlertHarness(t)
	config := h.apply(func(s *probe.ConfigSnapshot) {
		m := queuedDatabase(s)
		m.UpsideDown, m.MaxRetries = true, 2
	})
	for n, want := range []domain.Status{domain.StatusPending, domain.StatusPending, domain.StatusDown} {
		h.recordResult(config, asFailed(capacityResult(domain.ConditionStateWarning, 85)), time.Now().UTC().Add(time.Duration(n)*time.Second))
		h.expectState(want, n+1)
	}
	h.expectSent("capacity_condition UP", "status_change DOWN")
}

// Configuration-as-code changes a monitor's type in place and keeps settings
// that the new type does not use.
func TestEdgeTypeChangeRetiresCapacityState(t *testing.T) {
	h := newQueuedAlertHarness(t)
	config := h.apply(func(s *probe.ConfigSnapshot) { queuedDatabase(s) })
	for n := range 2 {
		h.recordResult(config, capacityResult(domain.ConditionStateWarning, 85), time.Now().UTC().Add(time.Duration(n)*time.Second))
	}
	h.expectSent("capacity_condition UP")
	config = h.apply(func(s *probe.ConfigSnapshot) {
		first := &s.Assignments[0]
		first.RequiredCapabilities, first.Monitor.Type, first.Monitor.AcceptedStatusCodes = []string{"checker.http.v1"}, "http", []string{"200-299"}
		first.Monitor.Config = json.RawMessage(`{"url":"https://example.test/","check_storage":true}`)
	})
	h.recordResult(config, ports.CheckResult{Status: domain.StatusUp}, time.Now().UTC().Add(2*time.Second))
	if left := certCount(t, h.store, "SELECT (SELECT COUNT(*) FROM edge_condition_state) + (SELECT COUNT(*) FROM edge_alerts WHERE status <> 'resolved')"); left != 0 {
		t.Fatalf("%d capacity rows or incidents left on a website monitor", left)
	}
	h.expectSent("capacity_condition UP")
}

// A gRPC server may answer that it does not know the health of a service. That
// is a result, but neither an outage nor a recovery.
func TestEdgeUnknownHealthIsRecorded(t *testing.T) {
	h := newQueuedAlertHarness(t)
	config := h.apply(nil)
	h.record(config, domain.StatusPending)
	h.expectState(domain.StatusPending, 0)
	h.expectSent()
	h.record(config, domain.StatusDown)
	h.record(config, domain.StatusPending)
	h.expectState(domain.StatusPending, 0)
	h.expectSent("status_change DOWN")
	h.record(config, domain.StatusUp)
	h.expectSent("status_change DOWN", "status_change UP")
}
