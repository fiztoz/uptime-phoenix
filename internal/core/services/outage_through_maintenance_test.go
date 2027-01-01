package services

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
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

func (h *directHub) sleep(d time.Duration) {
	time.Sleep(d)
	h.clock = time.Now().UTC()
}

// run plays the steps and returns what was sent, escalation steps included.
func (h *directHub) run(t *testing.T, steps string) string {
	t.Helper()
	ctx := t.Context()
	plan := strings.Fields(steps)
	sent := make([]string, 0, len(plan))
	for _, step := range plan {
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
		case "more-retries":
			h.m.MaxRetries = 4
		case "pause", "resume":
			h.m.Active = step == "resume"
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
			h.sleep(10 * time.Minute)
		case "moment":
			h.sleep(30 * time.Second)
		case "history": // Old results are deleted, or somebody clears the history.
			h.beats.heartbeats = h.beats.heartbeats[len(h.beats.heartbeats)-1:]
			h.beats.heartbeats[0].Important = false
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
	const firing, acked = domain.AlertStatusFiring, domain.AlertStatusAcked
	for _, tc := range []struct {
		name, steps, sent string
		open              string // the status of the alert that is open at the end
		resolved          int    // how often status-page incidents were resolved
	}{
		{"repaired in the window", "up down window end up up", "DOWN UP", "", 1},
		{"repaired in the window, with retries", "retries up down down window end down up up", "DOWN UP", "", 1},
		{"acknowledged and repaired in the window", "up down ack window end up up down", "DOWN UP DOWN", firing, 1},
		{"next outage has its own reminders and steps", "policy up down ack window end up down wait down", "DOWN UP DOWN step", firing, 1},
		{"still down after the window", "up down window end down down", "DOWN DOWN", firing, 0},
		{"acknowledged and still down after the window", "up down ack window end down down", "DOWN", acked, 0},
		{"acknowledged and still down, with retries", "retries up down down ack window end down down down", "DOWN", acked, 0},
		{"acknowledged, repaired after the window", "up down ack window end down up", "DOWN UP", "", 1},
		{"window without an outage", "up window end up", "", "", 0},
		{"a failed try without an outage", "retries up down up", "", "", 0},
		{"down in the window only", "up window window end up", "", "", 0},
		{"first down after the window", "up window end down up", "DOWN UP", "", 1},
		{"step due in the window waits", "policy up down window wait window", "DOWN", firing, 0},
		{"step due in the window is dropped by the repair", "policy up down window wait end up wait up", "DOWN UP", "", 1},
		{"step due before the first check after the window waits", "policy up down window wait end wait", "DOWN", firing, 0},
		{"step goes out if still down", "policy up down window wait end wait down wait", "DOWN DOWN step", firing, 0},
		{"left open by an earlier version", "up down leftover wait up up", "DOWN", "", 0},
		{"left open, checked at once", "up down leftover moment up", "DOWN", firing, 0}, // could be a check that still runs
		{"left open, seen first after a window", "up down leftover wait window end up up", "DOWN", "", 0},
		{"left open and acknowledged, down again", "up down ack leftover down", "DOWN DOWN", firing, 0},
		{"left open and acknowledged, down again after retries", "retries up down down ack leftover down down", "DOWN DOWN", firing, 0},
		{"left open, history deleted", "retries up down down ack leftover wait history up down down", "DOWN DOWN", firing, 0},
		{"open for a moment, history deleted", "up down history moment up", "DOWN UP", "", 1},
		{"new outage long after an old recovery", "up down up wait down leftover moment up", "DOWN UP DOWN", firing, 1},
		{"new outage, repaired a moment ago", "up down wait leftover moment up", "DOWN", firing, 0},
		{"left open, step due", "policy up down leftover wait up", "DOWN", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newDirectHub(t)
				if sent := h.run(t, tc.steps); sent != tc.sent {
					t.Errorf("sent %q; want %q", sent, tc.sent)
				}
				open, err := h.alertSvc.OpenAlert(t.Context(), h.m.ID)
				status := ""
				if open != nil {
					status = open.Status
				}
				if err != nil || status != tc.open {
					t.Errorf("open alert is %q, %v; want %q", status, err, tc.open)
				}
				if len(h.pages.ids) != tc.resolved {
					t.Errorf("status-page incidents resolved %d times; want %d", len(h.pages.ids), tc.resolved)
				}
			})
		})
	}
}

// A monitor can be edited or paused while it is down.
func TestOutageThroughMonitorChanges(t *testing.T) {
	for _, tc := range []struct{ name, steps, sent string }{
		{"more retries", "up down more-retries down down down down", "DOWN"},
		{"more retries, then repaired", "up down more-retries down up", "DOWN UP"},
		{"more retries count for the next outage", "up down more-retries down up down down down down", "DOWN UP"},
		{"more retries while a step waits", "policy up down more-retries down wait down", "DOWN step"},
		{"paused before the step is due", "policy up down pause wait wait", "DOWN"},
		{"still down when it is active again", "policy up down pause wait resume down wait", "DOWN step"},
		{"repaired when it is active again", "policy up down pause wait resume up wait", "DOWN UP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				if sent := newDirectHub(t).run(t, tc.steps); sent != tc.sent {
					t.Errorf("sent %q; want %q", sent, tc.sent)
				}
			})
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
