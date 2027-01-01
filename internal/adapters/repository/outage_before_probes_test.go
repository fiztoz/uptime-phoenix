package repository_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// setUpProbes turns a hub that sends alerts during the check into one that queues them.
func (h *hubAlerts) setUpProbes(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	seedInstallation(t, h.f)
	builder, _ := sourceConfigBuilder(t, h.f, h.f.db)
	now := time.Now().UTC()
	meta, err := builder.Prepare(ctx, "11111111-2222-4333-8444-555555555555", 0, now, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.active.ActivateLocal(ctx, ports.LocalActivationParams{Target: meta.ProbeConfigTarget, Revision: meta.Revision, SHA256: meta.SHA256, AppliedAt: now, AssignmentCount: -1}); err != nil {
		t.Fatal(err)
	}
	h.heartbeats.SetCheckSettings(checkSettings(t, h.f.db))
	h.heartbeats.SetMonitorNotificationRepo(h.repos.MonitorNotificationRepo)
	h.queue, h.revision = true, meta.Revision
	h.useProductionAuthority(t)
}

// Remote probes can be set up while a monitor is down.
func TestHubOutageBeforeProbesWereSetUp(t *testing.T) {
	for _, tc := range []struct{ name, before, after, sent string }{
		{"no active channel yet", "off down", "down on down", "DOWN"},
		{"no linked channel yet", "unlink down link", "down", "DOWN"},
		{"already alerted", "down", "down", "DOWN"},
		{"provider failed", "failing down working", "down", "DOWN"},
	} {
		for _, engine := range []string{"sqlite", "mariadb"} {
			t.Run(tc.name+"/"+engine, func(t *testing.T) {
				h := newHubAlerts(t, engine, false)
				h.play(t, tc.before)
				h.setUpProbes(t)
				if sent := h.play(t, tc.after); !slices.Equal(sent, strings.Fields(tc.sent)) {
					t.Fatalf("sent %q; want %q", sent, tc.sent)
				}
			})
		}
	}
}

// removeProbes turns it back into one that sends alerts during the check.
func (h *hubAlerts) removeProbes() {
	h.heartbeats.SetCheckSettings(nil)
	h.heartbeats.SetMonitorNotificationRepo(nil)
	h.queue, h.revision = false, 0
}

// Remote probes can also be removed while a monitor is down.
func TestHubOutageBeforeProbesWereRemoved(t *testing.T) {
	for _, tc := range []struct{ name, before, sent string }{
		{"already alerted", "down", "DOWN"},
		{"alert is still queued", "pause-queue down", "DOWN"},
		{"no active channel yet", "off down on", "DOWN"},
	} {
		for _, engine := range []string{"sqlite", "mariadb"} {
			t.Run(tc.name+"/"+engine, func(t *testing.T) {
				h := newHubAlerts(t, engine, true)
				h.play(t, tc.before)
				h.removeProbes()
				if sent := h.play(t, "down"); !slices.Equal(sent, strings.Fields(tc.sent)) {
					t.Fatalf("sent %q; want %q", sent, tc.sent)
				}
			})
		}
	}
}
