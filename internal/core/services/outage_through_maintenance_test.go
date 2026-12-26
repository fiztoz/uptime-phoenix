package services

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func (r *fakeHeartbeatRepo) GetLastConfirmed(_ context.Context, monitorID, beforeID int64, notAfter time.Time) (*domain.Heartbeat, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range slices.Backward(r.heartbeats) {
		if h.MonitorID == monitorID && h.ID < beforeID && h.Important && !h.Time.After(notAfter) &&
			(h.Status == domain.StatusUp || h.Status == domain.StatusDown) {
			return h, nil
		}
	}
	return nil, ports.ErrNotFound
}

// directHub is a hub without remote probes: checks, alerts and escalations as in production,
// with repositories in memory. Its clock can be moved.
type directHub struct {
	*escHarness
	beats      *fakeHeartbeatRepo
	heartbeats *HeartbeatService
	dispatcher *NotificationDispatcher
	first      *fakeNotifier
	pages      *countingResolver
	window     *fakeMaintenance
	m          *domain.Monitor
}

func newDirectHub(t *testing.T) *directHub {
	h := &directHub{escHarness: newEscHarness(t), beats: newFakeHeartbeatRepo(), first: &fakeNotifier{},
		pages: &countingResolver{}, window: &fakeMaintenance{}}
	h.m = h.monitor(nil)
	h.clock = time.Now().UTC()
	h.dispatcher = NewNotificationDispatcher(h.first, h.window)
	h.dispatcher.now = func() time.Time { return h.clock }
	h.dispatcher.SetAlertLifecycle(h.alertSvc)
	h.dispatcher.SetHeartbeatHistory(h.beats)
	h.dispatcher.SetEscalationStarter(h.svc)
	h.dispatcher.SetAutoResolver(h.pages)
	h.svc.SetMonitorState(h.beats, h.window)
	h.heartbeats = NewHeartbeatService(h.beats, newFakeBus())
	h.heartbeats.SetDispatcher(h.dispatcher)
	h.heartbeats.SetMaintenance(h.window)
	return h
}

// run plays the steps and returns what was sent, escalation steps included.
func (h *directHub) run(t *testing.T, steps string) string {
	t.Helper()
	ctx := t.Context()
	var sent []string
	for _, step := range strings.Fields(steps) {
		switch step {
		case "down", "up":
			status := domain.StatusDown
			if step == "up" {
				status = domain.StatusUp
			}
			if err := h.heartbeats.Record(ctx, h.m, ports.CheckResult{Status: status}); err != nil {
				t.Fatal(err)
			}
		case "window", "end":
			h.window.active = step == "window"
			if h.window.active { // What a check finds during a window doesn't matter.
				if err := h.heartbeats.Record(ctx, h.m, ports.CheckResult{Status: domain.StatusUp}); err != nil {
					t.Fatal(err)
				}
			}
		case "retries":
			h.m.MaxRetries = 1
		case "policy":
			p := h.policies.seed(true, domain.EscalationStep{StepOrder: 1, WaitMinutes: 5, NotificationIDs: []int64{100}})
			_ = h.assign.AssignMonitor(ctx, h.m.ID, p.ID)
		case "ack":
			open, err := h.alertSvc.OpenAlert(ctx, h.m.ID)
			if err != nil || open == nil {
				t.Fatalf("open alert = %v, %v", open, err)
			}
			if _, err := h.alertSvc.Acknowledge(ctx, open.ID, nil); err != nil {
				t.Fatal(err)
			}
		case "leftover": // What earlier versions left behind: UP again, the alert still open.
			h.heartbeats.SetDispatcher(nil)
			if err := h.heartbeats.Record(ctx, h.m, ports.CheckResult{Status: domain.StatusUp}); err != nil {
				t.Fatal(err)
			}
			h.heartbeats.SetDispatcher(h.dispatcher)
		case "wait":
			h.clock = h.clock.Add(10 * time.Minute)
		default:
			t.Fatalf("unknown step %q", step)
		}
		for _, call := range h.first.calls {
			sent = append(sent, call.status.String())
		}
		h.first.calls = nil
		before := h.notifier.count()
		h.runDue(t)
		for range h.notifier.count() - before {
			sent = append(sent, "step")
		}
	}
	return strings.Join(sent, " ")
}

func TestOutageThroughMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name, steps, sent string
		open              bool // an alert is still open at the end
		resolved          int  // how often status-page incidents were resolved
	}{
		{"repaired in the window", "up down window end up up", "DOWN UP", false, 1},
		{"repaired in the window, with retries", "retries up down down window end down up up", "DOWN UP", false, 1},
		{"acknowledged and repaired in the window", "up down ack window end up up down", "DOWN UP DOWN", true, 1},
		{"next outage has its own reminders and steps", "policy up down ack window end up down wait down", "DOWN UP DOWN step", true, 1},
		{"still down after the window", "up down window end down down", "DOWN DOWN", true, 0},
		{"acknowledged and still down after the window", "up down ack window end down down", "DOWN", true, 0},
		{"acknowledged and still down, with retries", "retries up down down ack window end down down down", "DOWN", true, 0},
		{"acknowledged, repaired after the window", "up down ack window end down up", "DOWN UP", false, 1},
		{"window without an outage", "up window end up", "", false, 0},
		{"a failed try without an outage", "retries up down up", "", false, 0},
		{"down in the window only", "up window window end up", "", false, 0},
		{"first down after the window", "up window end down up", "DOWN UP", false, 1},
		{"step due in the window waits", "policy up down window wait window", "DOWN", true, 0},
		{"step due in the window is dropped by the repair", "policy up down window wait end up wait up", "DOWN UP", false, 1},
		{"step due before the first check after the window waits", "policy up down window wait end wait", "DOWN", true, 0},
		{"step goes out if still down", "policy up down window wait end wait down wait", "DOWN DOWN step", true, 0},
		{"left open by an earlier version", "up down leftover wait up up", "DOWN", false, 0},
		{"left open, checked at once", "up down leftover up", "DOWN", true, 0}, // could be a check that still runs
		{"left open, seen first after a window", "up down leftover wait window end up up", "DOWN", false, 0},
		{"left open and acknowledged, down again", "up down ack leftover down", "DOWN DOWN", true, 0},
		{"left open and acknowledged, down again after retries", "retries up down down ack leftover down down", "DOWN DOWN", true, 0},
		{"left open, step due", "policy up down leftover wait up", "DOWN", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDirectHub(t)
			if sent := h.run(t, tc.steps); sent != tc.sent {
				t.Errorf("sent %q; want %q", sent, tc.sent)
			}
			open, err := h.alertSvc.OpenAlert(t.Context(), h.m.ID)
			if err != nil || (open != nil) != tc.open {
				t.Errorf("open alert = %v, %v; want one: %v", open, err, tc.open)
			}
			if len(h.pages.ids) != tc.resolved {
				t.Errorf("status-page incidents resolved %d times; want %d", len(h.pages.ids), tc.resolved)
			}
		})
	}
}

// In queue mode the commit owns alerts and messages, but not status pages.
func TestRepairInMaintenanceResolvesStatusPageInQueueMode(t *testing.T) {
	h := newDirectHub(t)
	h.dispatcher.SetOutboxDelivery(true)
	if sent := h.run(t, "up down window end up up"); sent != "" || len(h.pages.ids) != 1 {
		t.Fatalf("sent %q, incidents resolved %d times; want nothing and once", sent, len(h.pages.ids))
	}
}
