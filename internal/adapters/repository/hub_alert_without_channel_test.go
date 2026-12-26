package repository_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// hubAlerts is a hub with one monitor and one channel. It sends an alert in one of
// two ways: during the check, or from the queue when remote probes are set up.
type hubAlerts struct {
	reviewPipeline
	queue    bool
	revision int64
	window   reviewWindow
	paused   bool // the queue is not processed
	pages    int  // how often status-page incidents were resolved
}

// AutoResolveOnRecovery stands in for the status pages.
func (h *hubAlerts) AutoResolveOnRecovery(context.Context, int64) error {
	h.pages++
	return nil
}

// reviewWindow is a maintenance window that opens after the check has started: the
// check is stored as DOWN, but it sends nothing.
type reviewWindow struct{ open bool }

func (w *reviewWindow) IsActive(context.Context, int64) (bool, error) { return w.open, nil }

func newHubAlerts(t *testing.T, engine string, queue bool) *hubAlerts {
	h := &hubAlerts{reviewPipeline: newReviewPipeline(t, engine, queue), queue: queue, revision: 1}
	h.monitor.ResendInterval = 0
	if queue {
		h.useProductionAuthority(t)
	}
	h.start(true)
	return h
}

// start wires the alerts like a hub that was just started. A hub that stops before
// it starts an escalation is one without ladders.
func (h *hubAlerts) start(ladders bool) *services.EscalationService {
	notifier := services.NewNotificationService(h.repos.NotificationRepo, h.repos.MonitorNotificationRepo)
	notifier.RegisterSender(h.sender)
	escalations := services.NewEscalationService(h.repos.EscalationPolicyRepo, h.repos.EscalationAssignmentRepo,
		h.repos.AlertEscalationRepo, h.repos.AlertRepo, h.repos.MonitorRepo, h.repos.MonitorGroupRepo, notifier)
	escalations.SetAssignmentRepository(h.f.assignments)
	if h.queue {
		reader := h.active.(ports.LocalAppliedConfigReader)
		notifier.SetAppliedConfigReader(reader)
		escalations.SetAppliedConfigReader(reader)
		escalations.SetDeliveryOutbox(repository.NewEscalationOutboxStore(h.f.db, probe.LocalConfigEncoder{}))
	}
	history := h.repos.HeartbeatRepo.(interface {
		ports.HeartbeatRepository
		ports.HeartbeatConfirmedReader
	})
	escalations.SetMonitorState(history, &h.window)
	alerts := services.NewAlertService(h.repos.AlertRepo)
	alerts.SetEscalationCanceller(escalations)
	dispatcher := services.NewNotificationDispatcher(notifier, &h.window)
	dispatcher.SetAssignmentRepository(h.f.assignments)
	dispatcher.SetAlertLifecycle(alerts)
	dispatcher.SetThrottleRepository(repository.NewNotificationThrottleStore(h.f.db))
	dispatcher.SetOutboxDelivery(h.queue)
	dispatcher.SetHeartbeatHistory(history)
	dispatcher.SetAutoResolver(h)
	if ladders {
		dispatcher.SetEscalationStarter(escalations)
	}
	h.heartbeats.SetDispatcher(dispatcher)
	return escalations
}

// save changes a setting and applies it like the running hub.
func (h *hubAlerts) save(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := h.f.db.ExecContext(t.Context(), query, args...)
	h.apply(t, err)
}

func (h *hubAlerts) apply(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if h.queue {
		active, err := refreshService(t, h.f, h.f.db).Refresh(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		h.revision = active.Revision
	}
}

// play runs the steps and returns what was sent. Checks run three times: later ones must
// not repeat an alert.
func (h *hubAlerts) play(t *testing.T, steps string) []string {
	t.Helper()
	ctx := t.Context()
	links, err := h.repos.MonitorNotificationRepo.ListByMonitor(ctx, h.monitor.ID)
	if err != nil || len(links) != 1 {
		t.Fatal(links, err)
	}
	channel := links[0].NotificationID
	escalations := h.start(true)
	record := func(status domain.Status) {
		t.Helper()
		if err := h.heartbeats.Record(ctx, h.monitor, ports.CheckResult{Status: status, Message: "refused", AssignmentGeneration: 1, ConfigRevision: h.revision}); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range strings.Fields(steps) {
		switch step {
		case "on", "off":
			h.save(t, "UPDATE notifications SET active = ? WHERE id = ?", step == "on", channel)
		case "unlink":
			h.apply(t, h.repos.MonitorNotificationRepo.Detach(ctx, h.monitor.ID, channel))
		case "link":
			h.apply(t, h.repos.MonitorNotificationRepo.Attach(ctx, h.monitor.ID, channel, true))
		case "link-new":
			id := h.f.notification(t, h.f.user(t))
			h.exec(t, "UPDATE notifications SET config = ? WHERE id = ?", `{"url":"https://example.test/new"}`, id)
			h.apply(t, h.repos.MonitorNotificationRepo.Attach(ctx, h.monitor.ID, id, true))
		case "remind":
			h.monitor.ResendInterval = 60
			h.save(t, "UPDATE monitors SET resend_interval = 60 WHERE id = ?", h.monitor.ID)
		case "retry":
			h.monitor.MaxRetries = 2
			h.save(t, "UPDATE monitors SET max_retries = 2 WHERE id = ?", h.monitor.ID)
		case "second": // a second channel that is turned on by "on"
			h.apply(t, h.repos.MonitorNotificationRepo.Attach(ctx, h.monitor.ID, h.f.notification(t, h.f.user(t)), true))
			h.save(t, "UPDATE notifications SET active = ? WHERE id = ?", false, channel)
		case "policy":
			id := h.f.notification(t, h.f.user(t))
			policy := &domain.EscalationPolicy{UserID: h.f.user(t), Name: "ladder", Enabled: true,
				Steps: []domain.EscalationStep{{StepOrder: 1, NotificationIDs: []int64{id}}}}
			if err := h.repos.EscalationPolicyRepo.Create(ctx, policy); err != nil {
				t.Fatal(err)
			}
			if err := h.repos.EscalationAssignmentRepo.AssignMonitor(ctx, h.monitor.ID, policy.ID); err != nil {
				t.Fatal(err)
			}
			h.save(t, "UPDATE notifications SET config = ? WHERE id = ?", `{"url":"https://example.test/step"}`, id)
		case "ack":
			alert, err := h.repos.AlertRepo.GetOpenByMonitorID(ctx, h.monitor.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := services.NewAlertService(h.repos.AlertRepo).Acknowledge(ctx, alert.ID, nil); err != nil {
				t.Fatal(err)
			}
		case "late-window", "window-end":
			h.window.open = step == "late-window"
		case "failing":
			h.sender.err = errors.New("dial tcp: connection refused")
		case "working":
			h.sender.err = nil
		case "pause-queue", "resume-queue":
			h.paused = step == "pause-queue"
		case "retry-time": // The wait of every failed alert is over.
			h.exec(t, "UPDATE probe_delivery_intents SET available_at = ? WHERE status = 'retrying'", time.Now().UTC().Add(-time.Minute))
		case "unnoticed-up": // Earlier versions left the alert open after a window.
			h.heartbeats.SetDispatcher(nil)
			record(domain.StatusUp)
			escalations = h.start(true)
		case "minutes-later":
			at := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
			h.exec(t, "UPDATE heartbeats SET time = ?", at)
			h.exec(t, "UPDATE alerts SET fired_at = ?", at)
		case "restart":
			escalations = h.start(true)
		default:
			status := domain.StatusDown
			checks := 3
			switch step {
			case "up":
				status = domain.StatusUp
			case "window":
				status = domain.StatusMaintenance
			case "once":
				checks = 1
			case "stopped": // The hub stops at the start of an outage.
				escalations, checks = h.start(false), h.monitor.MaxRetries+1
			}
			for range checks {
				record(status)
				if _, err := escalations.RunDue(ctx); err != nil {
					t.Fatal(err)
				}
				if h.queue && !h.paused {
					h.send(t)
				}
			}
			if step == "stopped" {
				escalations = h.start(true)
			}
		}
	}
	sent := make([]string, 0, len(h.sender.alerts))
	for n, alert := range h.sender.alerts {
		name := alert.Status.String()
		if alert.EventKind == domain.DeliveryEventIncidentSummary {
			name = "WAS-DOWN"
		}
		if url, _ := h.sender.configs[n]["url"].(string); strings.HasPrefix(url, "https://example.test/") {
			name = strings.TrimPrefix(url, "https://example.test/") + ":" + name
		}
		sent = append(sent, name)
	}
	return sent
}

func TestHubOutageWithoutActiveChannelStaysDue(t *testing.T) {
	for _, tc := range []struct{ name, steps, sent string }{
		{"turned on later", "off down on down", "DOWN"},
		{"linked later", "unlink down link down", "DOWN"},
		{"with reminders", "remind off down on down", "DOWN"},
		{"first tried as a reminder", "remind off late-window down window-end down on down", "DOWN"},
		{"hub restarted", "off down restart on down", "DOWN"},
		{"window in between", "off down window down on down", "DOWN"},
		{"turned on in a window", "off down window on window down", "DOWN"},
		{"recovered later", "off down on down up", "DOWN UP"},
		{"recovered first", "off down up on up", ""},
		{"down again", "off down up on down", "DOWN"},
		{"acknowledged first", "off down ack on down", ""},
		{"turned off after the alert", "down off down on down", "DOWN"},
		{"another channel was told", "second down on down", "DOWN"},
		{"provider fails", "off down failing on down", "DOWN"},
		// Escalations have their own channels and don't wait for the others.
		{"escalation", "policy off down on down", "step:DOWN DOWN"},
		{"hub stopped before the escalation", "policy off stopped down", "step:DOWN"},
		{"hub stopped after retries", "retry policy off stopped down", "step:DOWN"},
		{"policy assigned in the outage", "off down policy down on down", "DOWN"},
		{"policy assigned right after the start", "off once policy down on down", "DOWN"},
		{"policy assigned before an early restart", "off once once policy restart down on down", "DOWN"},
		{"policy assigned before a restart", "off down policy restart down on down", "DOWN"},
	} {
		for _, engine := range []string{"sqlite", "mariadb"} {
			for _, mode := range []string{"direct", "queue"} {
				t.Run(tc.name+"/"+engine+"/"+mode, func(t *testing.T) {
					h := newHubAlerts(t, engine, mode == "queue")
					if sent := h.play(t, tc.steps); !slices.Equal(sent, strings.Fields(tc.sent)) {
						t.Fatalf("sent %q; want %q", sent, tc.sent)
					}
				})
			}
		}
	}
}
