package edge

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// The tests in this file cover alerts that were dropped before they were sent.
// The delivery worker drops an alert that may no longer be true or wanted, for
// example when a maintenance window starts. If the problem is still there at a
// later check, the alert has to be raised again: nobody has been told yet.

// window starts or ends a maintenance window, which the hub publishes as new
// settings.
func (h *queuedAlertHarness) window(active bool) *domain.EdgeResolvedConfig {
	h.t.Helper()
	return h.apply(func(s *probe.ConfigSnapshot) {
		now := time.Now().UTC()
		from, to := probe.Timestamp(now.Add(-time.Hour)), probe.Timestamp(now.Add(time.Hour))
		w := &s.MaintenanceWindows[0]
		w.Active, w.Strategy, w.CronExpr, w.Duration, w.StartDate, w.EndDate = active, "single", "", 0, &from, &to
	})
}

func linkBothChannels(s *probe.ConfigSnapshot) {
	first := &s.Assignments[0]
	first.NotificationIDs = []int64{queuedAlertChannel, queuedOtherChannel}
	first.NotificationLinks = append(slices.Clone(first.NotificationLinks), probe.ConfigNotificationLink{NotificationID: queuedOtherChannel})
}

// outcomes lists every queued alert of one channel in the order it was raised.
func (h *queuedAlertHarness) outcomes(channel int64) []string {
	h.t.Helper()
	var out []string
	if err := h.store.db.NewRaw("SELECT status FROM edge_delivery_outbox WHERE monitor_id = ? AND notification_id = ? ORDER BY source_seq", queuedAlertMonitor, channel).Scan(h.t.Context(), &out); err != nil {
		h.t.Fatal(err)
	}
	return out
}

type droppedAlertKind struct {
	name, alert string
	edit        func(*probe.ConfigSnapshot)
	checks      []ports.CheckResult
}

func droppedAlertKinds() []droppedAlertKind {
	expiry := time.Now().UTC().Add(5 * 24 * time.Hour).Truncate(time.Second)
	return []droppedAlertKind{
		{"outage", "status_change DOWN", func(*probe.ConfigSnapshot) {}, []ports.CheckResult{{Status: domain.StatusDown, Message: "refused"}}},
		{"certificate", "certificate_expiry UP", func(s *probe.ConfigSnapshot) { s.Assignments[0].Monitor.CertExpiryNotify = true }, []ports.CheckResult{certResult(5, expiry)}},
		{"capacity", "capacity_condition UP", func(s *probe.ConfigSnapshot) { queuedDatabase(s) }, []ports.CheckResult{capacityResult(domain.ConditionStateWarning, 84), capacityResult(domain.ConditionStateWarning, 85)}},
	}
}

// droppedAlert raises one alert, lets the first provider call fail and starts a
// maintenance window before the retry. check records the problem once more.
func (kind droppedAlertKind) droppedAlert(t *testing.T, edit func(*probe.ConfigSnapshot)) (*queuedAlertHarness, func(*domain.EdgeResolvedConfig, ...ports.CheckResult)) {
	t.Helper()
	h := newQueuedAlertHarness(t)
	at, checks := time.Now().UTC(), 0
	check := func(config *domain.EdgeResolvedConfig, results ...ports.CheckResult) {
		t.Helper()
		if len(results) == 0 {
			results = kind.checks[len(kind.checks)-1:]
		}
		for _, result := range results {
			h.recordResult(config, result, at.Add(time.Duration(checks)*time.Second))
			checks++
		}
	}
	config := h.apply(func(s *probe.ConfigSnapshot) {
		kind.edit(s)
		if edit != nil {
			edit(s)
		}
	})
	check(config, kind.checks...)
	h.sender.failOnce = true
	h.deliver(h.configs)
	h.sender.alerts = nil
	config = h.window(true)
	h.deliver(h.configs)
	check(config, ports.CheckResult{Status: domain.StatusUp})
	h.expectSent()
	if dropped := certCount(t, h.store, "SELECT COUNT(*) FROM edge_delivery_outbox WHERE status = 'superseded'"); dropped != 1 {
		t.Fatalf("%d waiting alerts were dropped by the window; want one", dropped)
	}
	return h, check
}

func TestEdgeAlertDroppedByMaintenanceIsRaisedAgain(t *testing.T) {
	for _, kind := range droppedAlertKinds() {
		t.Run(kind.name, func(t *testing.T) {
			h, check := kind.droppedAlert(t, nil)
			config := h.window(false)
			check(config)
			h.expectSent(kind.alert)
			h.restart()
			check(config)
			check(config)
			h.expectSent(kind.alert)
			// It is the same incident, so the hub gets no second one.
			if incidents, events := certCount(t, h.store, "SELECT COUNT(*) FROM edge_alerts WHERE transition_version = 1"), certCount(t, h.store, "SELECT COUNT(*) FROM edge_telemetry_outbox WHERE kind = 'alert.transition'"); incidents != 1 || events != 1 {
				t.Fatalf("%d incidents and %d incident events; want one of each", incidents, events)
			}
		})
	}
}

// Only the channel that missed the alert gets it again.
func TestEdgeDroppedAlertIsRaisedOnlyForItsChannel(t *testing.T) {
	for _, kind := range droppedAlertKinds() {
		t.Run(kind.name, func(t *testing.T) {
			h, check := kind.droppedAlert(t, linkBothChannels)
			config := h.window(false)
			check(config)
			check(config)
			h.expectSent(kind.alert)
			// Either channel can be the one whose first call failed.
			dropped, sent := h.outcomes(queuedAlertChannel), h.outcomes(queuedOtherChannel)
			if len(dropped) < len(sent) {
				dropped, sent = sent, dropped
			}
			if !slices.Equal(dropped, []string{domain.DeliveryStatusSuperseded, domain.DeliveryStatusSent}) || !slices.Equal(sent, []string{domain.DeliveryStatusSent}) {
				t.Fatalf("dropped channel %q, other channel %q", dropped, sent)
			}
		})
	}
}

// A monitor that was repaired during the window must not raise a false alarm.
func TestEdgeAlertDroppedByMaintenanceStaysQuietAfterRepair(t *testing.T) {
	h, check := droppedAlertKinds()[0].droppedAlert(t, nil)
	check(h.window(false), ports.CheckResult{Status: domain.StatusUp})
	h.expectSent("incident_summary UP")
}

// A window can start again before the new alert is sent.
func TestEdgeAlertDroppedTwiceIsRaisedAgain(t *testing.T) {
	for _, kind := range droppedAlertKinds() {
		t.Run(kind.name, func(t *testing.T) {
			h, check := kind.droppedAlert(t, nil)
			check(h.window(false))
			h.window(true)
			h.expectSent()
			check(h.window(false))
			h.expectSent(kind.alert)
		})
	}
}

// A changed capacity state replaces the dropped alert instead of adding to it.
func TestEdgeDroppedCapacityAlertFollowsItsState(t *testing.T) {
	h, check := droppedAlertKinds()[2].droppedAlert(t, nil)
	failed := capacityResult(domain.ConditionStateError, 97)
	check(h.window(false), failed, failed)
	h.expectSent("capacity_condition UP")
	if got := h.sender.alerts[0].ConditionState; got != domain.ConditionStateError {
		t.Fatalf("sent the state %s; want the error that replaced the warning", got)
	}
}

// An edited channel never gets the alert that was queued for its old settings.
// It gets a new one from the next failed check.
func TestEdgeAlertDroppedByChannelChangeIsRaisedAgain(t *testing.T) {
	type edit = func(*probe.ConfigSnapshot)
	active := func(on bool) edit { return func(s *probe.ConfigSnapshot) { s.NotificationChannels[0].Active = on } }
	paused := func(on bool) edit { return func(s *probe.ConfigSnapshot) { s.Assignments[0].Active = !on } }
	for _, tc := range []struct {
		name  string
		edits []edit
		sends int
	}{
		{"edited", []edit{queuedChannelConfig(`{"url":"https://example.test/edited"}`)}, 1},
		{"template edited", []edit{func(s *probe.ConfigSnapshot) { s.NotificationTemplates[0].BodyTemplate = `{"edited":{{json.message}}}` }}, 1},
		{"disabled", []edit{active(false)}, 0},
		{"disabled and enabled again", []edit{active(false), active(true)}, 1},
		{"monitor paused and resumed", []edit{paused(true), paused(false)}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := waitingAlert(t)
			var config *domain.EdgeResolvedConfig
			for _, change := range tc.edits {
				config = h.apply(change)
				h.deliver(h.configs)
			}
			for range 2 {
				h.record(config, domain.StatusDown)
				h.deliver(h.configs)
			}
			if len(h.sender.alerts) != tc.sends {
				t.Fatalf("%d alerts sent; want %d: %q", len(h.sender.alerts), tc.sends, h.outcomes(queuedAlertChannel))
			}
			if tc.sends == 0 {
				return
			}
			if got := h.outcomes(queuedAlertChannel); !slices.Equal(got, []string{domain.DeliveryStatusSuperseded, domain.DeliveryStatusSent}) {
				t.Fatalf("outcomes %q; want the old alert dropped and a new one sent", got)
			}
			// The new alert names the settings it was raised under.
			var version int64
			if err := h.store.db.NewRaw("SELECT notification_version FROM edge_delivery_outbox WHERE status = 'sent'").Scan(t.Context(), &version); err != nil || version != config.Metadata.Revision {
				t.Fatalf("sent under channel version %d (%v); want %d", version, err, config.Metadata.Revision)
			}
		})
	}
}

// A window or a pause can last longer than the probe keeps old alerts.
func TestEdgeDroppedAlertSurvivesCleanup(t *testing.T) {
	for _, kind := range droppedAlertKinds() {
		t.Run(kind.name, func(t *testing.T) {
			h, check := kind.droppedAlert(t, nil)
			h.store.retention = RetentionPolicy{MaxBytes: 1 << 20, MaxAge: time.Hour}
			sweep := func(kept int) {
				t.Helper()
				if err := h.store.SweepRetention(t.Context(), time.Now().UTC().Add(8*24*time.Hour)); err != nil {
					t.Fatal(err)
				}
				if got := certCount(t, h.store, "SELECT COUNT(*) FROM edge_delivery_outbox WHERE status = 'superseded'"); got != kept {
					t.Fatalf("the clean-up kept %d dropped alerts; want %d", got, kept)
				}
			}
			sweep(1)
			config := h.window(false)
			check(config)
			h.expectSent(kind.alert)
			sweep(0) // the channel has been told by now
			check(config)
			h.expectSent(kind.alert)
		})
	}
}

// The clean-up goes by the time an alert ended. An older alert that was dropped
// last must not outlive the newer one that was sent, or the channel would seem to
// have missed it.
func TestEdgeCleanupKeepsTheNewestAlert(t *testing.T) {
	h := newQueuedAlertHarness(t)
	config := h.apply(func(s *probe.ConfigSnapshot) { queuedDatabase(s) })
	at, checks := time.Now().UTC().Add(-time.Minute), 0
	check := func(state domain.ConditionState, percent float64) {
		t.Helper()
		h.recordResult(config, capacityResult(state, percent), at.Add(time.Duration(checks)*time.Second))
		checks++
	}
	check(domain.ConditionStateWarning, 84)
	check(domain.ConditionStateWarning, 84)
	h.sender.failOnce = true
	h.deliver(h.configs)
	h.sender.alerts = nil
	check(domain.ConditionStateError, 97)
	check(domain.ConditionStateError, 97)
	// The error is sent while the warning still waits for its next attempt.
	worker := services.NewEdgeDeliveryService(h.store, h.configs, h.store, nil, func(string) (ports.NotificationSender, bool) { return h.sender, true })
	if _, err := worker.ProcessNext(t.Context(), testIdentity().ProbeID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	h.expectSent("capacity_condition UP")
	var ended []int64
	if err := h.store.db.NewRaw("SELECT outcome_at FROM edge_delivery_outbox ORDER BY source_seq").Scan(t.Context(), &ended); err != nil || len(ended) != 2 || ended[0] <= ended[1] {
		t.Fatalf("the alerts ended at %v (%v); want the older one last", ended, err)
	}
	h.store.retention = RetentionPolicy{MaxBytes: 1 << 20, MaxAge: time.Hour}
	for _, end := range []int64{ended[1], ended[0]} {
		if err := h.store.SweepRetention(t.Context(), time.UnixMicro(end+1).Add(7*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		check(domain.ConditionStateError, 97)
		h.expectSent("capacity_condition UP")
	}
	if got := h.outcomes(queuedAlertChannel); !slices.Equal(got, []string{domain.DeliveryStatusSent}) {
		t.Fatalf("the clean-up kept %q; want only the newest alert", got)
	}
}

// Reminders about a lost hub connection share one source sequence. The clean-up
// must not keep all of them while the connection stays lost.
func TestEdgeCleanupKeepsOneConnectionReminder(t *testing.T) {
	s, _, authority := watchdogFixture(t)
	s.retention = RetentionPolicy{MaxBytes: 1 << 20, MaxAge: time.Hour}
	record := watchdogOpening()
	for n := range 3 {
		record.DeliveryIntents[0].DeliveryID = fmt.Sprintf("f3d93199-1731-4c64-9345-c6eebf9babd%d", n)
		state, err := s.CommitWatchdog(t.Context(), authority, record)
		if err != nil {
			t.Fatal(err)
		}
		record.ExpectedVersion, record.Incident = state.Version, nil
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE edge_delivery_outbox SET status = 'sent', attempt = 1, outcome_at = available_at"); err != nil {
		t.Fatal(err)
	}
	if reminders, sequences := certCount(t, s, "SELECT COUNT(*) FROM edge_delivery_outbox"), certCount(t, s, "SELECT COUNT(DISTINCT source_seq) FROM edge_delivery_outbox"); reminders != 3 || sequences != 1 {
		t.Fatalf("%d alerts with %d sequences; want 3 with one", reminders, sequences)
	}
	if err := s.SweepRetention(t.Context(), time.Now().UTC().Add(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if kept := certCount(t, s, "SELECT COUNT(*) FROM edge_delivery_outbox"); kept != 1 {
		t.Fatalf("the clean-up kept %d alerts; want one", kept)
	}
}

// Every check reads the alerts of the open incident. There can be thousands of them
// when a problem goes on for days, and a check that needs more time than the
// scheduler allows is lost.
func TestEdgeCheckWithThousandsOfAlerts(t *testing.T) {
	for _, kind := range droppedAlertKinds() {
		t.Run(kind.name, func(t *testing.T) {
			h, _ := kind.droppedAlert(t, nil)
			config := h.window(false)
			var columns []string
			if err := h.store.db.NewRaw("SELECT name FROM pragma_table_info('edge_delivery_outbox')").Scan(t.Context(), &columns); err != nil {
				t.Fatal(err)
			}
			values := slices.Clone(columns)
			for n, column := range columns {
				switch column {
				case "delivery_id":
					values[n] = "printf('00000000-0000-4000-8000-%012x', n)"
				case "source_seq", "source_transition_version":
					values[n] += " + n"
				}
			}
			if _, err := h.store.db.ExecContext(t.Context(), fmt.Sprintf(`WITH RECURSIVE copies(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM copies WHERE n < 8000)
 INSERT INTO edge_delivery_outbox (%s) SELECT %s FROM edge_delivery_outbox, copies`, strings.Join(columns, ","), strings.Join(values, ","))); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if _, err := services.NewEdgeRecordingService(h.store, h.store, nil).Record(ctx, config, config.Assignments[0], kind.checks[len(kind.checks)-1], time.Now().UTC()); err != nil {
				t.Fatalf("record: %v", err)
			}
			h.expectSent(kind.alert)
		})
	}
}

// A clock that was set back makes later checks look older than the outage. The
// alert still goes out, and only once.
func TestEdgeDroppedAlertSurvivesClockChange(t *testing.T) {
	for _, kind := range droppedAlertKinds() {
		t.Run(kind.name, func(t *testing.T) {
			h, _ := kind.droppedAlert(t, nil)
			config, back := h.window(false), time.Now().UTC().Add(-time.Hour)
			for n := range 3 {
				h.recordResult(config, kind.checks[len(kind.checks)-1], back.Add(time.Duration(n)*time.Second))
				h.expectSent(kind.alert)
			}
		})
	}
}

// linkOtherChannel replaces the monitor's only channel.
func linkOtherChannel(s *probe.ConfigSnapshot) {
	first := &s.Assignments[0]
	first.NotificationIDs = []int64{queuedOtherChannel}
	first.NotificationLinks = []probe.ConfigNotificationLink{{NotificationID: queuedOtherChannel}}
}

// The channel that replaces the only one gets the alert that the old one never got.
func TestEdgeReplacedChannelGetsTheAlert(t *testing.T) {
	for _, kind := range droppedAlertKinds() {
		t.Run(kind.name, func(t *testing.T) {
			h := newQueuedAlertHarness(t)
			at, checks := time.Now().UTC(), 0
			check := func(config *domain.EdgeResolvedConfig, results ...ports.CheckResult) {
				t.Helper()
				for _, result := range results {
					h.recordResult(config, result, at.Add(time.Duration(checks)*time.Second))
					checks++
				}
			}
			last := kind.checks[len(kind.checks)-1]
			check(h.apply(kind.edit), kind.checks...)
			h.sender.failOnce = true
			h.deliver(h.configs)
			h.expectOutcomes(queuedAlertChannel, domain.DeliveryStatusRetrying)
			config := h.apply(linkOtherChannel)
			h.expectSent()
			h.expectOutcomes(queuedAlertChannel, domain.DeliveryStatusSuperseded)
			for range 3 {
				check(config, last)
				h.expectSent(kind.alert)
			}
			h.expectOutcomes(queuedOtherChannel, domain.DeliveryStatusSent)
			// Somebody was told, so from now on only channels that missed it are due.
			for range 3 {
				config = h.apply(func(s *probe.ConfigSnapshot) {
					linkOtherChannel(s)
					linkBothChannels(s)
					s.Assignments[0].NotificationLinks[0].NotificationID = queuedAlertChannel
				})
				check(config, last)
				h.expectSent(kind.alert, kind.alert)
			}
			h.expectOutcomes(queuedAlertChannel, domain.DeliveryStatusSuperseded, domain.DeliveryStatusSent)
		})
	}
}

func (h *queuedAlertHarness) expectOutcomes(channel int64, want ...string) {
	h.t.Helper()
	if got := h.outcomes(channel); !slices.Equal(got, want) {
		h.t.Fatalf("alerts of channel %d: %q; want %q", channel, got, want)
	}
}

// A recovery message that waits for its next try is wrong once the monitor is down again.
func TestEdgeOldRecoveryIsNotSentDuringTheNextOutage(t *testing.T) {
	const down, up, summary = "status_change DOWN", "status_change UP", "incident_summary UP"
	for _, tc := range []struct {
		name  string
		first string // the alert that was sent before the recovery
		again domain.Status
		want  []string
	}{
		{"down again", down, domain.StatusDown, []string{down, down}},
		{"still up", down, domain.StatusUp, []string{down, up}},
		{"the summary is the only notice", "", domain.StatusDown, []string{summary, down}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newQueuedAlertHarness(t)
			config := h.apply(nil)
			h.record(config, domain.StatusDown)
			if tc.first != "" {
				h.expectSent(tc.first)
			}
			h.record(config, domain.StatusUp)
			h.sender.failOnce = true
			h.deliver(h.configs)
			h.record(config, tc.again)
			h.expectSent(tc.want...)
		})
	}
}
