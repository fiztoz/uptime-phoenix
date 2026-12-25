package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/notifier"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// queuedAlertHarness runs the real probe delivery path: snapshot decoding,
// encryption, activation, check recording, SQLite outbox and authorization.
// Only the check result and the provider are controlled.
type queuedAlertHarness struct {
	t        *testing.T
	store    *Store
	dir      string
	configs  *services.EdgeConfigService
	sender   *certCapturingSender
	snapshot probe.ConfigSnapshot
}

const (
	queuedAlertMonitor = int64(42)
	queuedAlertChannel = int64(10)
	queuedOtherMonitor = int64(43)
	queuedOtherChannel = int64(12)
)

func newQueuedAlertHarness(t *testing.T) *queuedAlertHarness {
	t.Helper()
	data, err := os.ReadFile("../../probe/testdata/v1/valid/config-snapshot-http.json")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := probe.DecodeConfigSnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.HubID, snapshot.ProbeID = testHubID, testIdentity().ProbeID
	snapshot.Watchdog.Enabled = false
	snapshot.MaintenanceWindows[0].Active = false
	first := &snapshot.Assignments[0]
	first.ProxyBindingKey = nil
	first.Monitor.MaxRetries, first.Monitor.ResendInterval, first.Monitor.CertExpiryNotify = 0, 0, false
	second := *first
	second.MonitorID, second.MaintenanceIDs = queuedOtherMonitor, []int64{}
	second.NotificationIDs = []int64{queuedOtherChannel}
	second.NotificationLinks = []probe.ConfigNotificationLink{{NotificationID: queuedOtherChannel}}
	snapshot.Assignments = append(snapshot.Assignments, second)
	other := snapshot.NotificationChannels[0]
	other.ID, other.TemplateID, other.Config = queuedOtherChannel, nil, json.RawMessage(`{"url":"https://example.test/other"}`)
	snapshot.NotificationChannels = append(snapshot.NotificationChannels, other)

	store, dir := testStore(t)
	store.telemetry = probe.EdgeTelemetryEncoder{}
	enroll(t, store)
	h := &queuedAlertHarness{t: t, dir: dir, sender: &certCapturingSender{}, snapshot: snapshot}
	h.use(store)
	return h
}

func (h *queuedAlertHarness) use(store *Store) {
	h.t.Helper()
	protector, err := auth.NewProbeConfigProtector(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		h.t.Fatal(err)
	}
	h.store = store
	h.configs = services.NewEdgeConfigService(store, store, probe.NewEdgeConfigDecoder(checker.Get, notifier.Get), protector)
}

func (h *queuedAlertHarness) restart() {
	h.t.Helper()
	if err := h.store.Close(); err != nil {
		h.t.Fatal(err)
	}
	h.use(certStoreReopen(h.t, h.dir))
}

// apply saves one settings change the way the hub publishes it: a complete
// document at a new revision, which every dependency version follows.
func (h *queuedAlertHarness) apply(edit func(*probe.ConfigSnapshot)) *domain.EdgeResolvedConfig {
	h.t.Helper()
	encoded, err := json.Marshal(h.snapshot)
	if err != nil {
		h.t.Fatal(err)
	}
	next, err := probe.DecodeConfigSnapshot(encoded)
	if err != nil {
		h.t.Fatalf("copy document: %v", err)
	}
	next.Revision++
	if edit != nil {
		edit(&next)
	}
	for n := range next.NotificationChannels {
		next.NotificationChannels[n].Version = next.Revision
	}
	for n := range next.NotificationTemplates {
		next.NotificationTemplates[n].Version = next.Revision
	}
	for n := range next.ProxyBindings {
		next.ProxyBindings[n].Version = next.Revision
	}
	for n := range next.EscalationPolicies {
		next.EscalationPolicies[n].Version = next.Revision
	}
	document, err := json.Marshal(next)
	if err != nil {
		h.t.Fatal(err)
	}
	resolved, err := h.configs.Apply(h.t.Context(), document, 1, time.Now().UTC())
	if err != nil {
		h.t.Fatalf("apply revision %d: %v", next.Revision, err)
	}
	h.snapshot = next
	return resolved
}

func (h *queuedAlertHarness) record(config *domain.EdgeResolvedConfig, status domain.Status) {
	h.t.Helper()
	h.recordResult(config, ports.CheckResult{Status: status, Message: "controlled result"}, time.Now().UTC())
}

func (h *queuedAlertHarness) recordResult(config *domain.EdgeResolvedConfig, result ports.CheckResult, at time.Time) {
	h.t.Helper()
	for _, a := range config.Assignments {
		if a.Monitor.ID != queuedAlertMonitor {
			continue
		}
		if _, err := services.NewEdgeRecordingService(h.store, h.store, nil).Record(h.t.Context(), config, a, result, at); err != nil {
			h.t.Fatalf("record: %v", err)
		}
		return
	}
	h.t.Fatal("monitor missing from configuration")
}

// deliver lets every backoff elapse, then runs the worker until it is idle.
func (h *queuedAlertHarness) deliver(configs ports.EdgeConfigReader) {
	h.t.Helper()
	if _, err := h.store.db.ExecContext(h.t.Context(), "UPDATE edge_delivery_outbox SET available_at = ? WHERE status IN ('pending','retrying')", time.Now().Add(-time.Minute).UnixMicro()); err != nil {
		h.t.Fatal(err)
	}
	worker := services.NewEdgeDeliveryService(h.store, configs, h.store, nil, func(string) (ports.NotificationSender, bool) { return h.sender, true })
	for range 8 {
		worked, err := worker.ProcessNext(h.t.Context(), testIdentity().ProbeID)
		if err != nil {
			h.t.Fatalf("deliver: %v", err)
		}
		if !worked {
			return
		}
	}
	h.t.Fatal("delivery worker did not become idle")
}

type queuedAlertRow struct {
	Status              string
	NotificationVersion int64
	ConfigRevision      int64
	Attempt             int64
}

func (h *queuedAlertHarness) row(status domain.Status) queuedAlertRow {
	h.t.Helper()
	var rows []queuedAlertRow
	if err := h.store.db.NewRaw("SELECT status, notification_version, config_revision, attempt FROM edge_delivery_outbox WHERE monitor_id = ? AND check_status = ?", queuedAlertMonitor, int(status)).Scan(h.t.Context(), &rows); err != nil {
		h.t.Fatal(err)
	}
	if len(rows) != 1 {
		h.t.Fatalf("queued alerts for status %d: %+v", status, rows)
	}
	return rows[0]
}

func (h *queuedAlertHarness) lastOutcome() string {
	h.t.Helper()
	var payload []byte
	if err := h.store.db.NewRaw("SELECT payload FROM edge_telemetry_outbox ORDER BY seq DESC LIMIT 1").Scan(h.t.Context(), &payload); err != nil {
		h.t.Fatal(err)
	}
	return string(payload)
}

// waitingAlert leaves one outage alert waiting to retry after a provider error.
func waitingAlert(t *testing.T) (*queuedAlertHarness, int64) {
	t.Helper()
	h := newQueuedAlertHarness(t)
	config := h.apply(nil)
	h.record(config, domain.StatusDown)
	h.sender.failOnce = true
	h.deliver(h.configs)
	if got := h.row(domain.StatusDown); got.Status != domain.DeliveryStatusRetrying || got.Attempt != 1 || len(h.sender.alerts) != 0 {
		t.Fatalf("alert is not waiting to retry: %+v sends=%d", got, len(h.sender.alerts))
	}
	return h, config.Metadata.Revision
}

func queuedChannelConfig(config string) func(*probe.ConfigSnapshot) {
	return func(s *probe.ConfigSnapshot) { s.NotificationChannels[0].Config = json.RawMessage(config) }
}

// TestEdgeWaitingAlertAcrossConfigChange covers what happens to an alert that is
// waiting to retry when the probe applies new settings and then restarts.
func TestEdgeWaitingAlertAcrossConfigChange(t *testing.T) {
	const original, edited = `{"url":"https://example.test/hook"}`, `{"url":"https://example.test/edited"}`
	type edits []func(*probe.ConfigSnapshot)
	for _, tc := range []struct {
		name  string
		edits edits
		sent  bool
	}{
		{"this monitor edited", edits{func(s *probe.ConfigSnapshot) { s.Assignments[0].Monitor.Description = "edited" }}, true},
		{"other monitor removed", edits{func(s *probe.ConfigSnapshot) { s.Assignments = s.Assignments[:1] }}, true},
		{"other channel edited", edits{func(s *probe.ConfigSnapshot) { s.NotificationChannels[1].Config = json.RawMessage(edited) }}, true},
		{"channel renamed", edits{func(s *probe.ConfigSnapshot) { s.NotificationChannels[0].Name = "On call" }}, true},
		{"several edits", edits{nil, func(s *probe.ConfigSnapshot) { s.Assignments[1].Monitor.Interval = 30 }, nil}, true},
		{"channel edited", edits{queuedChannelConfig(edited)}, false},
		{"channel edited and restored", edits{queuedChannelConfig(edited), queuedChannelConfig(original)}, false},
		{"template edited", edits{func(s *probe.ConfigSnapshot) {
			s.NotificationTemplates[0].BodyTemplate = `{"edited":{{json.message}}}`
		}}, false},
		{"channel disabled", edits{func(s *probe.ConfigSnapshot) { s.NotificationChannels[0].Active = false }}, false},
		{"channel replaced", edits{func(s *probe.ConfigSnapshot) {
			s.Assignments[0].NotificationIDs = []int64{queuedOtherChannel}
			s.Assignments[0].NotificationLinks[0].NotificationID = queuedOtherChannel
		}}, false},
		{"monitor paused", edits{func(s *probe.ConfigSnapshot) { s.Assignments[0].Active = false }}, false},
		{"monitor removed", edits{func(s *probe.ConfigSnapshot) {
			s.Assignments = s.Assignments[1:]
			s.MaintenanceWindows = s.MaintenanceWindows[:0]
		}}, false},
		{"monitor assigned again", edits{func(s *probe.ConfigSnapshot) { s.Assignments[0].Generation++ }}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, origin := waitingAlert(t)
			for _, edit := range tc.edits {
				h.apply(edit)
			}
			h.restart()
			h.deliver(h.configs)
			got := h.row(domain.StatusDown)
			want, sends := domain.DeliveryStatusSuperseded, 0
			if tc.sent {
				want, sends = domain.DeliveryStatusSent, 1
			}
			if got.Status != want || got.Attempt != 2 || len(h.sender.alerts) != sends {
				t.Fatalf("outcome %+v sends=%d; want %s sends=%d", got, len(h.sender.alerts), want, sends)
			}
			// The hub matches an outcome to the settings the alert was raised under.
			if got.NotificationVersion != origin || got.ConfigRevision != origin || !strings.Contains(h.lastOutcome(), fmt.Sprintf(`"notification_version":"%d"`, origin)) {
				t.Fatalf("alert identity was rewritten: %+v origin=%d outcome=%s", got, origin, h.lastOutcome())
			}
			if tc.sent && (h.sender.alerts[0].Status != domain.StatusDown || h.sender.alerts[0].MonitorID != queuedAlertMonitor) {
				t.Fatalf("wrong alert: %+v", h.sender.alerts[0])
			}
			h.apply(nil)
			h.restart()
			h.deliver(h.configs)
			if len(h.sender.alerts) != sends {
				t.Fatalf("finished alert sent again: %d sends", len(h.sender.alerts))
			}
		})
	}
}

// TestEdgeWaitingAlertKindTurnedOff covers the two alert kinds with their own
// switch on the monitor. Turning the switch off has to stop an alert that is
// still waiting: certificate incidents stay open without it, and a capacity
// incident is only closed by the next check. The same goes for a new monitor
// type, which configuration-as-code can set without touching the switch.
func TestEdgeWaitingAlertKindTurnedOff(t *testing.T) {
	expiry := time.Now().UTC().Add(5 * 24 * time.Hour).Truncate(time.Second)
	monitor := func(s *probe.ConfigSnapshot) *probe.ConfigMonitor { return &s.Assignments[0].Monitor }
	storage := func(enabled bool) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"engine":"postgres","connection_string":"postgres://db.example.test/app","check_storage":%t}`, enabled))
	}
	becomes := func(kind, config string, codes ...string) func(*probe.ConfigSnapshot) {
		return func(s *probe.ConfigSnapshot) {
			monitor(s).Type, monitor(s).Config, monitor(s).AcceptedStatusCodes = kind, json.RawMessage(config), append([]string{}, codes...)
			s.Assignments[0].RequiredCapabilities = []string{"checker." + kind + ".v1"}
		}
	}
	for _, kind := range []struct {
		name             string
		on, off, retyped func(*probe.ConfigSnapshot)
		checks           []ports.CheckResult
	}{
		{"certificate",
			func(s *probe.ConfigSnapshot) { monitor(s).CertExpiryNotify = true },
			func(s *probe.ConfigSnapshot) { monitor(s).CertExpiryNotify = false },
			becomes("tcp", `{"hostname":"example.test","port":443}`),
			[]ports.CheckResult{certResult(5, expiry)}},
		{"capacity",
			func(s *probe.ConfigSnapshot) {
				monitor(s).Type, monitor(s).Config, monitor(s).AcceptedStatusCodes = "database", storage(true), []string{}
				s.Assignments[0].RequiredCapabilities = []string{"checker.database.v1"}
			},
			func(s *probe.ConfigSnapshot) { monitor(s).Config = storage(false) },
			becomes("http", `{"url":"https://example.test/","check_storage":true}`, "200-299"),
			[]ports.CheckResult{capacityResult(domain.ConditionStateWarning, 84), capacityResult(domain.ConditionStateWarning, 85)}},
	} {
		for _, tc := range []struct {
			name string
			edit func(*probe.ConfigSnapshot)
			sent bool
		}{
			{"unrelated edit", nil, true},
			{"turned off", kind.off, false},
			{"other monitor type", kind.retyped, false},
		} {
			t.Run(kind.name+" "+tc.name, func(t *testing.T) {
				h := newQueuedAlertHarness(t)
				config := h.apply(kind.on)
				for n, check := range kind.checks {
					h.recordResult(config, check, time.Now().UTC().Add(time.Duration(n)*time.Second))
				}
				h.sender.failOnce = true
				h.deliver(h.configs)
				if got := h.row(domain.StatusUp); got.Status != domain.DeliveryStatusRetrying || len(h.sender.alerts) != 0 {
					t.Fatalf("alert is not waiting to retry: %+v sends=%d", got, len(h.sender.alerts))
				}
				h.apply(tc.edit)
				h.restart()
				h.deliver(h.configs)
				want, sends := domain.DeliveryStatusSuperseded, 0
				if tc.sent {
					want, sends = domain.DeliveryStatusSent, 1
				}
				if got := h.row(domain.StatusUp); got.Status != want || len(h.sender.alerts) != sends {
					t.Fatalf("outcome %+v sends=%d; want %s sends=%d", got, len(h.sender.alerts), want, sends)
				}
			})
		}
	}
}

func TestEdgeWaitingAlertUnreadableHistoryIsNotSent(t *testing.T) {
	h, origin := waitingAlert(t)
	h.apply(nil)
	if _, err := h.store.db.ExecContext(t.Context(), "UPDATE edge_config SET protected_payload = zeroblob(length(protected_payload)) WHERE revision = ?", origin); err != nil {
		t.Fatal(err)
	}
	h.deliver(h.configs)
	if got := h.row(domain.StatusDown); got.Status != domain.DeliveryStatusSuperseded || len(h.sender.alerts) != 0 {
		t.Fatalf("unproven channel used: %+v sends=%d", got, len(h.sender.alerts))
	}
}

func TestEdgeWaitingAlertRecoveryAcrossConfigChange(t *testing.T) {
	t.Run("recovered before the outage alert was sent", func(t *testing.T) {
		h, _ := waitingAlert(t)
		h.record(h.apply(nil), domain.StatusUp)
		h.deliver(h.configs)
		if got := h.row(domain.StatusDown); got.Status != domain.DeliveryStatusSuperseded {
			t.Fatalf("old outage alert: %+v", got)
		}
		if len(h.sender.alerts) != 1 || h.sender.alerts[0].Status != domain.StatusUp {
			t.Fatalf("want one recovery summary, got %+v", h.sender.alerts)
		}
	})
	t.Run("recovery alert waiting", func(t *testing.T) {
		h := newQueuedAlertHarness(t)
		config := h.apply(nil)
		h.record(config, domain.StatusDown)
		h.deliver(h.configs)
		h.record(config, domain.StatusUp)
		h.sender.failOnce = true
		h.deliver(h.configs)
		if got := h.row(domain.StatusUp); got.Status != domain.DeliveryStatusRetrying || len(h.sender.alerts) != 1 {
			t.Fatalf("recovery is not waiting to retry: %+v sends=%d", got, len(h.sender.alerts))
		}
		h.apply(nil)
		h.restart()
		h.deliver(h.configs)
		if got := h.row(domain.StatusUp); got.Status != domain.DeliveryStatusSent || len(h.sender.alerts) != 2 || h.sender.alerts[1].Status != domain.StatusUp {
			t.Fatalf("recovery alert lost: %+v sends=%d", got, len(h.sender.alerts))
		}
	})
}

// applyAfterLoad applies new settings right after the worker read the old ones.
type applyAfterLoad struct {
	*services.EdgeConfigService
	apply func()
}

func (r *applyAfterLoad) Load(ctx context.Context) (*domain.EdgeResolvedConfig, error) {
	config, err := r.EdgeConfigService.Load(ctx)
	if apply := r.apply; apply != nil {
		r.apply = nil
		apply()
	}
	return config, err
}

func TestEdgeWaitingAlertConfigAppliedDuringSend(t *testing.T) {
	h, _ := waitingAlert(t)
	h.deliver(&applyAfterLoad{EdgeConfigService: h.configs, apply: func() { h.apply(nil) }})
	if got := h.row(domain.StatusDown); got.Status != domain.DeliveryStatusSent || got.Attempt != 2 || len(h.sender.alerts) != 1 {
		t.Fatalf("alert lost to a change during authorization: %+v sends=%d", got, len(h.sender.alerts))
	}
}
