package repository_test

import (
	"slices"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// An alert that is still waiting is dropped when a maintenance window starts or
// its channel changes. If the monitor fails again afterwards, the alert has to
// be raised again: nobody has been told yet.
func TestLocalDeliveryDroppedAlertIsRaisedAgain(t *testing.T) {
	const down, summary = "status_change DOWN", "incident_summary UP"
	for _, engine := range []string{"sqlite", "mariadb"} {
		for _, tc := range []struct {
			name string
			want []string
		}{
			{"maintenance", []string{down}},
			{"maintenance, one of two channels", []string{down}},
			{"maintenance, repaired meanwhile", []string{summary}},
			{"maintenance, acknowledged", nil},
			{"channel edited", []string{down}},
			{"channel edited while another one waits", []string{down, down}},
			{"channel disabled", nil},
			{"channel disabled and enabled again", []string{down}},
			{"monitor paused and resumed", []string{down}},
			{"clock set back", nil},
		} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				p := newReviewPipeline(t, engine, true)
				p.monitor.ResendInterval = 0
				ctx := t.Context()
				p.useProductionAuthority(t)

				revision := int64(1)
				save := func(query string, args ...any) {
					t.Helper()
					if _, err := p.f.db.ExecContext(ctx, query, args...); err != nil {
						t.Fatal(err)
					}
					active, err := refreshService(t, p.f, p.f.db).Refresh(ctx)
					if err != nil || active.Revision <= revision {
						t.Fatalf("settings were not applied: %+v %v", active, err)
					}
					revision = active.Revision
				}
				check := func(status domain.Status) {
					t.Helper()
					if err := p.heartbeats.Record(ctx, p.monitor, ports.CheckResult{Status: status, Message: "refused", AssignmentGeneration: 1, ConfigRevision: revision}); err != nil {
						t.Fatal(err)
					}
					time.Sleep(20 * time.Millisecond) // the last check before sending uses the database clock
				}
				now := time.Now().UTC()
				if tc.name == "maintenance, one of two channels" || tc.name == "channel edited while another one waits" {
					second := p.f.notification(t, p.f.user(t))
					if err := p.repos.MonitorNotificationRepo.Attach(ctx, p.monitor.ID, second, true); err != nil {
						t.Fatal(err)
					}
					save("UPDATE monitors SET description = 'two channels' WHERE id = ?", p.monitor.ID)
				}
				check(domain.StatusDown)
				if tc.name == "maintenance, one of two channels" {
					claimed, err := p.outbox.ClaimDeliveries(ctx, domain.LocalProbeID, time.Now().UTC(), 5*time.Minute, 1)
					if err != nil || len(claimed) != 1 {
						t.Fatal(claimed, err)
					}
					if err := p.consumer.ProcessOne(ctx, claimed[0]); err != nil || len(p.sender.alerts) != 1 {
						t.Fatalf("first channel: sends=%d err=%v", len(p.sender.alerts), err)
					}
					p.sender.alerts = nil
				}
				var restore func()
				switch tc.name {
				case "channel edited":
					save("UPDATE notifications SET config = ?", `{"url":"https://edited.example.test"}`)
				case "channel edited while another one waits":
					links, err := p.repos.MonitorNotificationRepo.ListByMonitor(ctx, p.monitor.ID)
					if err != nil || len(links) != 2 {
						t.Fatal(links, err)
					}
					waiting := "UPDATE probe_delivery_intents SET available_at = ? WHERE notification_id = ?"
					if _, err := p.f.db.ExecContext(ctx, waiting, now.Add(time.Hour), links[0].NotificationID); err != nil {
						t.Fatal(err)
					}
					save("UPDATE notifications SET config = ? WHERE id = ?", `{"url":"https://edited.example.test"}`, links[1].NotificationID)
					restore = func() {
						check(domain.StatusDown)
						p.send(t)
						if _, err := p.f.db.ExecContext(ctx, waiting, time.Now().UTC(), links[0].NotificationID); err != nil {
							t.Fatal(err)
						}
					}
				case "channel disabled":
					save("UPDATE notifications SET active = ?", false)
				case "channel disabled and enabled again":
					save("UPDATE notifications SET active = ?", false)
					restore = func() { save("UPDATE notifications SET active = ?", true) }
				case "monitor paused and resumed":
					save("UPDATE monitors SET active = ? WHERE id = ?", false, p.monitor.ID)
					restore = func() { save("UPDATE monitors SET active = ? WHERE id = ?", true, p.monitor.ID) }
				default:
					window := &domain.MaintenanceWindow{UserID: p.f.user(t), Title: "work", Strategy: "single", Active: true, StartDate: now.Add(-time.Hour), EndDate: now.Add(time.Hour), Timezone: "UTC"}
					if err := p.repos.MaintenanceRepo.Create(ctx, window); err != nil {
						t.Fatal(err)
					}
					if err := p.repos.MaintenanceWindowMonitorRepo.Assign(ctx, window.ID, p.monitor.ID); err != nil {
						t.Fatal(err)
					}
					save("UPDATE maintenance_windows SET title = 'started' WHERE id = ?", window.ID)
					restore = func() { save("UPDATE maintenance_windows SET active = ? WHERE id = ?", false, window.ID) }
				}
				p.send(t)
				var dropped int
				if err := p.f.db.NewSelect().TableExpr("probe_delivery_intents").ColumnExpr("COUNT(*)").Where("status = ?", domain.DeliveryStatusSuperseded).Scan(ctx, &dropped); err != nil || dropped != 1 || len(p.sender.alerts) != 0 {
					t.Fatalf("the waiting alert was not dropped: dropped=%d sends=%d err=%v", dropped, len(p.sender.alerts), err)
				}
				if tc.name == "maintenance, acknowledged" {
					alert, err := p.repos.AlertRepo.GetOpenByMonitorID(ctx, p.monitor.ID)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := services.NewAlertService(p.repos.AlertRepo).Acknowledge(ctx, alert.ID, nil); err != nil {
						t.Fatal(err)
					}
				}
				if restore != nil {
					restore()
				}
				next := domain.StatusDown
				switch tc.name {
				case "maintenance, repaired meanwhile":
					next = domain.StatusUp
				case "clock set back": // the outage began an hour from now
					for table, column := range map[string]string{"probe_incidents": "started_at", "alerts": "fired_at", "notification_throttles": "last_attempt_at", "probe_delivery_intents": "available_at"} {
						if _, err := p.f.db.ExecContext(ctx, "UPDATE "+table+" SET "+column+" = ?", now.Add(time.Hour)); err != nil {
							t.Fatal(err)
						}
					}
				}
				for range 3 { // later checks must not repeat it
					check(next)
					p.send(t)
				}
				var sent []string
				for _, alert := range p.sender.alerts {
					sent = append(sent, alert.EventKind+" "+alert.Status.String())
				}
				if !slices.Equal(sent, tc.want) {
					t.Fatalf("sent %q; want %q", sent, tc.want)
				}
			})
		}
	}
}
