package repository_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// The steps are those of hubAlerts.play. "window" is a check during a maintenance window.
func TestHubOutageThroughMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name, steps   string
		direct, queue string // what is sent; "-" if the case is not for this mode
		open          bool   // an alert is still open at the end
		pages         int    // how often status-page incidents are resolved
	}{
		{"repaired", "down window up", "DOWN UP", "DOWN UP", false, 1},
		{"repaired with retries", "retry down window up", "DOWN UP", "DOWN UP", false, 1},
		{"one more failed try after the window", "retry down window once up", "DOWN UP", "DOWN UP", false, 1},
		{"acknowledged and repaired", "down ack window up down", "DOWN UP DOWN", "DOWN UP DOWN", true, 1},
		{"next outage escalates again", "down ack window up policy down", "DOWN UP DOWN step:DOWN", "-", true, 1},
		{"still down", "down window down", "DOWN DOWN", "DOWN", true, 0},
		{"acknowledged and still down", "down ack window down", "DOWN", "DOWN", true, 0},
		{"acknowledged and still down with retries", "retry down ack window down", "DOWN", "DOWN", true, 0},
		{"no outage", "up window up", "", "", false, 0},
		{"failed try without an outage", "retry up once up", "", "", false, 0},
		{"left open by an earlier version", "down unnoticed-up minutes-later up", "DOWN", "-", false, 0},
		{"left open, then another window", "down unnoticed-up minutes-later window up up", "DOWN", "-", false, 0},
		{"left open and acknowledged, then down", "down ack unnoticed-up down", "DOWN DOWN", "-", true, 0},
		{"left open, then retries", "retry down ack unnoticed-up down", "DOWN DOWN", "-", true, 0},
	} {
		for _, engine := range []string{"sqlite", "mariadb"} {
			for mode, want := range map[string]string{"direct": tc.direct, "queue": tc.queue} {
				if want == "-" {
					continue
				}
				t.Run(tc.name+"/"+engine+"/"+mode, func(t *testing.T) {
					h := newHubAlerts(t, engine, mode == "queue")
					if sent := h.play(t, tc.steps); !slices.Equal(sent, strings.Fields(want)) {
						t.Errorf("sent %q; want %q", sent, want)
					}
					_, err := h.repos.AlertRepo.GetOpenByMonitorID(t.Context(), h.monitor.ID)
					if err != nil && !errors.Is(err, ports.ErrNotFound) || (err == nil) != tc.open {
						t.Errorf("open alert: %v; want one: %v", err, tc.open)
					}
					if h.pages != tc.pages {
						t.Errorf("status-page incidents resolved %d times; want %d", h.pages, tc.pages)
					}
				})
			}
		}
	}
}

// Alerts of an outage that nobody was told about are due for the channels that the monitor
// has now. A try that fails counts as sent here, too.
func TestHubReplacedChannelGetsTheAlert(t *testing.T) {
	for _, tc := range []struct{ name, steps, sent string }{
		{"before the first try", "pause-queue down unlink link-new resume-queue down", "new:DOWN"},
		{"after a failed try", "failing down unlink link-new working retry-time down", "DOWN new:DOWN"},
		{"linked later", "pause-queue down unlink resume-queue down link-new down", "new:DOWN"},
		{"an escalation step was sent", "policy pause-queue down unlink link-new resume-queue down", "step:DOWN new:DOWN"},
		{"recovery", "pause-queue down unlink link-new resume-queue down up", "new:DOWN new:UP"},
		{"the old channel was told", "down unlink link-new down", "DOWN"},
		{"another channel was told", "down link-new down", "DOWN"},
		{"acknowledged", "pause-queue down unlink link-new ack resume-queue down", ""},
	} {
		for _, engine := range []string{"sqlite", "mariadb"} {
			t.Run(tc.name+"/"+engine, func(t *testing.T) {
				h := newHubAlerts(t, engine, true)
				if sent := h.play(t, tc.steps); !slices.Equal(sent, strings.Fields(tc.sent)) {
					t.Fatalf("sent %q; want %q", sent, tc.sent)
				}
			})
		}
	}
}

func TestHubOldRecoveryIsNotSentDuringTheNextOutage(t *testing.T) {
	for _, tc := range []struct{ name, steps, sent string }{
		{"down again", "down failing up working down retry-time down", "DOWN UP DOWN"},
		{"down again and acknowledged", "down failing up working down ack retry-time down", "DOWN UP DOWN"},
		{"down again and up again", "down failing up working down up retry-time up", "DOWN UP DOWN UP UP"},
		{"still up", "down failing up working retry-time up", "DOWN UP UP"},
		// The summary is the only notice of the first outage.
		{"summary", "failing down up working down retry-time down", "DOWN WAS-DOWN DOWN WAS-DOWN"},
	} {
		for _, engine := range []string{"sqlite", "mariadb"} {
			t.Run(tc.name+"/"+engine, func(t *testing.T) {
				h := newHubAlerts(t, engine, true)
				if sent := h.play(t, tc.steps); !slices.Equal(sent, strings.Fields(tc.sent)) {
					t.Fatalf("sent %q; want %q", sent, tc.sent)
				}
			})
		}
	}
}
