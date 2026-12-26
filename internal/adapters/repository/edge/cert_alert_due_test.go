package edge

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
)

// A certificate alert is raised once per threshold. When no channel is active at
// that moment, nobody is told, so the alert has to stay due.
func TestEdgeCertificateAlertWaitsForAChannel(t *testing.T) {
	for _, off := range []struct {
		name string
		edit func(*probe.ConfigSnapshot)
	}{
		{"disabled", func(s *probe.ConfigSnapshot) { s.NotificationChannels[0].Active = false }},
		{"unlinked", func(s *probe.ConfigSnapshot) {
			s.Assignments[0].NotificationIDs, s.Assignments[0].NotificationLinks = []int64{}, []probe.ConfigNotificationLink{}
		}},
	} {
		// A number is a check that finds so many days left.
		for _, tc := range []struct {
			name, steps, sent string // sent lists the thresholds of the alerts
			events            int    // incident changes reported to the hub
		}{
			{"turned on later", "off 5 5 on 5 restart 5", "7", 1},
			{"next threshold while off", "off 20 13 on 13 13", "14", 3},
			{"next threshold after a late alert", "off 20 on 20 13 13", "30 14", 3},
			{"turned on in a window", "off 5 window on 5 clear 5 5", "7", 1},
			{"renewed while off", "off 5 renewed on renewed", "", 2},
			{"turned off after the alert", "5 off 5 on 5", "7", 1},
			{"next threshold after the alert", "20 off 13 on 13 13", "30 14", 3},
			// Older versions deleted sent alerts after a week. Their incidents must
			// not look unsent, so an upgrade leaves all open ones as they are.
			{"upgrade long after the alert", "5 forget upgrade 5", "7", 1},
			{"upgrade while off", "off 5 upgrade on 5", "", 1},
			// A probe can run an older version again for a while.
			{"renewed under an older version", "off 5 older renewed newer on renewed", "", 2},
			{"sent by an older version", "off 20 on older 13 newer 13", "14", 3},
		} {
			t.Run(off.name+"/"+tc.name, func(t *testing.T) {
				h := newQueuedAlertHarness(t)
				config := h.apply(func(s *probe.ConfigSnapshot) { s.Assignments[0].Monitor.CertExpiryNotify = true })
				links := h.snapshot.Assignments[0]
				start := time.Now().UTC()
				expiry := start.Add(5 * 24 * time.Hour).Truncate(time.Second)
				older := false
				for n, step := range strings.Fields(tc.steps) {
					days := 0
					switch step {
					case "off":
						config = h.apply(off.edit)
					case "on":
						config = h.apply(func(s *probe.ConfigSnapshot) {
							s.NotificationChannels[0].Active = true
							s.Assignments[0].NotificationIDs, s.Assignments[0].NotificationLinks = links.NotificationIDs, links.NotificationLinks
						})
					case "window", "clear":
						config = h.window(step == "window")
					case "restart":
						h.restart()
					case "older", "newer":
						older = step == "older"
					case "forget":
						if _, err := h.store.db.ExecContext(t.Context(), "DELETE FROM edge_delivery_outbox"); err != nil {
							t.Fatal(err)
						}
					case "upgrade":
						for _, direction := range []string{"down", "up"} {
							if err := execCutoverMigration(t, h.store, "019_certificate_alert_due.tx."+direction+".sql"); err != nil {
								t.Fatal(err)
							}
						}
					case "renewed":
						days, expiry = 200, start.AddDate(0, 0, 200).Truncate(time.Second)
					default:
						var err error
						if days, err = strconv.Atoi(step); err != nil {
							t.Fatal(err)
						}
					}
					if days > 0 {
						due := certCount(t, h.store, "SELECT COALESCE(MAX(alert_due_version), 0) FROM edge_cert_alert_state")
						h.recordResult(config, certResult(days, expiry), start.Add(time.Duration(n)*time.Second))
						if older { // An older version does not know this column.
							if _, err := h.store.db.ExecContext(t.Context(), "UPDATE edge_cert_alert_state SET alert_due_version = ?", due); err != nil {
								t.Fatal(err)
							}
						}
					}
					h.deliver(h.configs)
				}
				sent := make([]string, 0, len(h.sender.alerts))
				for _, alert := range h.sender.alerts {
					sent = append(sent, strconv.Itoa(alert.CertThreshold))
				}
				if got := strings.Join(sent, " "); got != tc.sent {
					t.Errorf("sent %q; want %q", got, tc.sent)
				}
				if got := certCount(t, h.store, "SELECT COUNT(*) FROM edge_telemetry_outbox WHERE kind = 'alert.transition'"); got != tc.events {
					t.Errorf("%d incident changes reported to the hub; want %d", got, tc.events)
				}
			})
		}
	}
}

// One channel has the alert. Another one that is turned on later gets the next.
func TestEdgeCertificateAlertIsNotRepeatedForALateChannel(t *testing.T) {
	h := newQueuedAlertHarness(t)
	other := func(active bool) func(*probe.ConfigSnapshot) {
		return func(s *probe.ConfigSnapshot) {
			s.Assignments[0].Monitor.CertExpiryNotify = true
			for n := range s.NotificationChannels {
				if s.NotificationChannels[n].ID == queuedOtherChannel {
					s.NotificationChannels[n].Active = active
				}
			}
		}
	}
	now := time.Now().UTC()
	expiry := now.Add(5 * 24 * time.Hour).Truncate(time.Second)
	config := h.apply(func(s *probe.ConfigSnapshot) { linkBothChannels(s); other(false)(s) })
	h.recordResult(config, certResult(20, expiry), now)
	h.expectSent("certificate_expiry UP")
	config = h.apply(other(true))
	h.recordResult(config, certResult(20, expiry), now.Add(time.Second))
	h.expectSent("certificate_expiry UP")
	h.recordResult(config, certResult(13, expiry), now.Add(2*time.Second))
	h.expectSent("certificate_expiry UP", "certificate_expiry UP", "certificate_expiry UP")
}
