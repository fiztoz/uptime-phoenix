package repository_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// queuedAlert is one row of the hub's alert queue.
type queuedAlert struct {
	bun.BaseModel           `bun:"table:probe_delivery_intents"`
	DeliveryID              string `bun:",pk"`
	SourceAlertID           string
	SourceTransitionVersion int64
	ProbeID                 string
	NotificationID          int64
	NotificationVersion     int64
	EventKind               string
	MonitorID               *int64
	AssignmentGeneration    *int64
	StreamID                *string
	SourceSeq               int64
	ConfigRevision          int64
	CheckStatus             domain.Status
	CheckOutput             string
	ObservedAt              time.Time
	IncidentStatus          string
	StartedAt               time.Time
	ResolvedAt              *time.Time
	AvailableAt             time.Time
	Status                  string
	Attempt                 int64
	LeaseToken              *string
	LeasedAt                *time.Time
	OutcomeAt               *time.Time
	CreatedAt               time.Time
}

// alertOf returns alert number n of an outage. It was due at the given time.
func alertOf(source *domain.RegionalIncident, n int, channel int64, about domain.Status, status string, due time.Time) queuedAlert {
	token := "lease"
	row := queuedAlert{
		DeliveryID: fmt.Sprintf("11111111-2222-4333-8444-%012d", n), SourceAlertID: source.SourceAlertID, SourceTransitionVersion: 1, ProbeID: source.ProbeID,
		NotificationID: channel, NotificationVersion: 1, EventKind: domain.DeliveryEventStatusChange, MonitorID: &source.MonitorID, AssignmentGeneration: &source.AssignmentGeneration,
		StreamID: &token, SourceSeq: 1, ConfigRevision: 1, CheckStatus: about, ObservedAt: due, IncidentStatus: domain.AlertStatusFiring, StartedAt: source.StartedAt,
		AvailableAt: due, Status: status, CreatedAt: due,
	}
	if source.Scope == domain.IncidentScopeProbeConnection {
		row.EventKind, row.MonitorID, row.AssignmentGeneration, row.StreamID = domain.DeliveryEventProbeConnection, nil, nil, nil
	}
	if about == domain.StatusUp {
		row.IncidentStatus, row.ResolvedAt = domain.AlertStatusResolved, &due
	}
	if status != domain.DeliveryStatusPending {
		row.Attempt, row.LeaseToken, row.LeasedAt, row.OutcomeAt = 1, &token, &due, &due
	}
	return row
}

func (f probeRegistryFixture) outage(t *testing.T, source *domain.RegionalIncident, ended *time.Time) {
	t.Helper()
	if err := f.incidents.PutIncident(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	if ended != nil {
		source.Status, source.TransitionVersion, source.ResolvedAt = domain.AlertStatusResolved, 2, ended
		if err := f.incidents.PutIncident(t.Context(), source); err != nil {
			t.Fatal(err)
		}
	}
}

func deliveryStore(db *bun.DB) *repository.RegionalCommitStore {
	return repository.NewRegionalCommitStore(db)
}

// Sent alerts must not pile up. Those of an outage that goes on are different: they tell
// whether somebody knows about it.
func TestFinishedDeliveriesAreDeleted(t *testing.T) {
	const sent, failed, dropped, waiting = domain.DeliveryStatusSent, domain.DeliveryStatusFailed, domain.DeliveryStatusSuperseded, domain.DeliveryStatusPending
	const down, up = domain.StatusDown, domain.StatusUp
	type alert struct {
		daysAgo int
		channel int64
		about   domain.Status
		status  string
		stays   bool
	}
	outages := []struct {
		name        string
		began, over int // Days ago. An outage that goes on is over 0 days ago.
		connection  bool
		alerts      []alert
	}{
		{"ended long ago", 12, 10, false, []alert{{12, 1, down, sent, false}, {11, 2, down, failed, false}, {11, 3, down, dropped, false}, {10, 1, up, sent, false}, {10, 2, up, waiting, true}}},
		{"ended some days ago", 12, 5, false, []alert{{12, 1, down, sent, false}, {8, 1, down, sent, true}, {8, 2, down, sent, true}, {5, 1, up, sent, true}}},
		{"goes on", 30, 0, false, []alert{
			{30, 1, down, sent, false}, {20, 1, down, sent, false}, {4, 1, down, sent, true}, {3, 1, down, sent, true},
			{30, 2, down, dropped, false}, {29, 2, down, sent, true}, {28, 2, down, dropped, false}, {27, 2, down, dropped, true},
			{30, 3, down, failed, true},
			{30, 4, down, waiting, true}, {29, 4, down, waiting, true},
		}},
		{"lost probe", 12, 10, true, []alert{{12, 1, down, sent, false}, {10, 1, up, sent, false}}},
		{"probe is still lost", 12, 0, true, []alert{{12, 1, down, sent, false}, {11, 1, down, sent, true}}},
	}
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			monitor := localMonitor(t, f)
			f.remote(t, probeRegistryID1, "edge")
			now := time.Now().UTC().Truncate(time.Microsecond)
			var rows []queuedAlert
			var want []string
			add := func(source *domain.RegionalIncident, a alert, label string) {
				row := alertOf(source, len(rows), a.channel, a.about, a.status, now.AddDate(0, 0, -a.daysAgo))
				row.CheckOutput = label
				rows = append(rows, row)
				if a.stays {
					want = append(want, label)
				}
			}
			for n, o := range outages {
				source := availabilityIncident(fmt.Sprintf("99999999-2222-4333-8444-%012d", n), monitor, domain.LocalProbeID, now.AddDate(0, 0, -o.began))
				if o.connection {
					source.Scope, source.SubjectKind, source.ProbeID, source.MonitorID, source.AssignmentGeneration = domain.IncidentScopeProbeConnection, domain.IncidentSubjectWatchdog, probeRegistryID1, 0, 0
				}
				var ended *time.Time
				if o.over > 0 {
					at := now.AddDate(0, 0, -o.over)
					ended = &at
				}
				f.outage(t, source, ended)
				for _, a := range o.alerts {
					add(source, a, fmt.Sprintf("%s: alert from %d days ago for channel %d, %s", o.name, a.daysAgo, a.channel, a.status))
				}
				if n == 0 { // More than fits into two batches.
					for range 2100 {
						add(source, alert{11, 1, down, sent, false}, "one of many")
					}
				}
			}
			if _, err := f.db.NewInsert().Model(&rows).Exec(t.Context()); err != nil {
				t.Fatal(err)
			}
			for _, expected := range []int{len(rows) - len(want), 0} {
				if deleted, err := deliveryStore(f.db).DeleteFinishedDeliveries(t.Context(), now.AddDate(0, 0, -7)); err != nil || deleted != expected {
					t.Fatalf("deleted %d alerts, want %d: %v", deleted, expected, err)
				}
				var left []string
				if err := f.db.NewSelect().Table("probe_delivery_intents").Column("check_output").Order("delivery_id").Scan(t.Context(), &left); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(left, want) {
					t.Fatalf("left:\n%s\nwant:\n%s", strings.Join(left, "\n"), strings.Join(want, "\n"))
				}
			}
		})
	}
}

// A check result, a reminder or an acknowledgement locks all alerts of its outage.
func TestCleanupAfterADeadlock(t *testing.T) {
	f := newProbeRegistryFixture(t, "mariadb")
	now := time.Now().UTC().Truncate(time.Microsecond)
	ended := now.AddDate(0, 0, -10)
	source := availabilityIncident(incidentLocalID, localMonitor(t, f), domain.LocalProbeID, ended)
	f.outage(t, source, &ended)
	rows := []queuedAlert{
		alertOf(source, 1, 1, domain.StatusDown, domain.DeliveryStatusSent, ended),
		alertOf(source, 2, 2, domain.StatusDown, domain.DeliveryStatusSent, ended),
	}
	if _, err := f.db.NewInsert().Model(&rows).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	lock := func(row queuedAlert) string {
		return "SELECT * FROM probe_delivery_intents WHERE delivery_id = '" + row.DeliveryID + "' FOR UPDATE"
	}
	peer, deleted := reopenConfigDB(t, f), 0
	err := loseDeadlock(t, f.db, peer, lock(rows[1]), lock(rows[0]), func(ctx context.Context) (err error) {
		deleted, err = deliveryStore(peer).DeleteFinishedDeliveries(ctx, now.AddDate(0, 0, -7))
		return err
	})
	if err != nil || deleted != len(rows) {
		t.Fatalf("deleted %d alerts, want %d: %v", deleted, len(rows), err)
	}
	assertTableCount(t, f, "probe_delivery_intents", 0)
}

// An outage can last longer than sent alerts are kept.
func TestCleanupDuringALongOutage(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		for _, told := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/told=%v", engine, told), func(t *testing.T) {
				p := newReviewPipeline(t, engine, true)
				p.set(t, "resend_interval = 0")
				p.apply(t)
				p.record(t, domain.StatusDown)
				if told {
					p.send(t)
				} else { // For example by a maintenance window.
					p.exec(t, "UPDATE probe_delivery_intents SET status = ?, outcome_at = available_at", domain.DeliveryStatusSuperseded)
				}
				began := time.Now().UTC().AddDate(0, 0, -30).Truncate(time.Microsecond)
				p.exec(t, "UPDATE probe_incidents SET started_at = ?", began)
				p.exec(t, "UPDATE probe_delivery_intents SET available_at = ?, created_at = ?, started_at = ?", began, began, began)
				if deleted, err := deliveryStore(p.f.db).DeleteFinishedDeliveries(t.Context(), time.Now().UTC().AddDate(0, 0, -7)); err != nil || deleted != 0 {
					t.Fatalf("deleted %d alerts of an outage that goes on: %v", deleted, err)
				}
				before := len(p.sender.alerts)
				if told {
					p.record(t, domain.StatusUp)
				} else {
					p.record(t, domain.StatusDown)
				}
				p.send(t)
				alerts := p.sender.alerts[before:]
				if len(alerts) != 1 || told && (alerts[0].Status != domain.StatusUp || alerts[0].EventKind != domain.DeliveryEventStatusChange) || !told && alerts[0].Status != domain.StatusDown {
					t.Fatalf("alerts after the cleanup: %+v", alerts)
				}
			})
		}
	}
}

// The hub looks for due alerts every second, so it must not pass all finished ones. During an
// outage, every check asks for the dropped ones. A claim must not sort, because MariaDB would
// lock every due alert for that. The cleanup must not sort for every batch.
func TestDeliveriesAreFoundWithTheirIndex(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			p := newReviewPipeline(t, engine, true)
			db, now := p.f.db, time.Now().UTC().Truncate(time.Microsecond)
			// plans returns how the database runs the queries of run that read the queue.
			plans := func(run func() error) (plans []string) {
				t.Helper()
				var queries []string
				hook := &replayAssignmentLockHook{after: func(_ context.Context, e *bun.QueryEvent) {
					if strings.Contains(e.Query, "probe_delivery_intents") && strings.HasPrefix(e.Query, "SELECT") {
						queries = append(queries, e.Query)
					}
				}}
				attachInPlaceQueryHook(db, hook)
				if err := run(); err != nil {
					t.Fatal(err)
				}
				hook.after = nil
				for _, query := range queries {
					explain := "EXPLAIN "
					if engine == "sqlite" {
						explain = "EXPLAIN QUERY PLAN "
					}
					var steps []map[string]any
					if err := db.NewRaw(explain+strings.ReplaceAll(query, "?", "\\?")).Scan(t.Context(), &steps); err != nil || len(steps) == 0 {
						t.Fatalf("%s: %v", query, err)
					}
					plan := ""
					for _, step := range steps {
						if engine == "sqlite" {
							plan += fmt.Sprintf("%s; ", step["detail"])
						} else {
							plan += fmt.Sprintf("%s: %s %s %s; ", step["table"], step["type"], step["key"], step["Extra"])
						}
					}
					plans = append(plans, plan)
				}
				return plans
			}
			sorts := func(plan string) bool {
				return strings.Contains(plan, "filesort") || strings.Contains(plan, "TEMP B-TREE")
			}

			lookups := func() {
				t.Helper()
				lookups := plans(func() error {
					_, err := deliveryStore(db).OldestDueDelivery(t.Context(), domain.LocalProbeID, now)
					return err
				})
				if len(lookups) != 3 {
					t.Fatalf("%d lookups: %q", len(lookups), lookups)
				}
				for _, plan := range lookups {
					if !strings.Contains(plan, "idx_probe_delivery_status") || sorts(plan) {
						t.Errorf("lookup: %s", plan)
					}
				}
			}
			lookups() // MariaDB prefers another index while the queue is almost empty.
			// So many are finished and so few are waiting that MariaDB would like to sort.
			source := availabilityIncident(incidentLocalID, p.monitor.ID, domain.LocalProbeID, now.AddDate(0, 0, -2))
			p.f.outage(t, source, nil)
			alerts := make([]queuedAlert, 2020)
			for n := range alerts {
				status := domain.DeliveryStatusSent
				if n < 20 {
					status = domain.DeliveryStatusPending
				}
				alerts[n] = alertOf(source, n, 1, domain.StatusDown, status, now.Add(-time.Duration(n)*time.Minute))
			}
			if _, err := db.NewInsert().Model(&alerts).Exec(t.Context()); err != nil {
				t.Fatal(err)
			}
			if engine == "mariadb" {
				p.exec(t, "ANALYZE TABLE probe_delivery_intents")
			}
			lookups()
			claims := plans(func() error {
				_, err := deliveryStore(db).ClaimNextDelivery(t.Context(), domain.LocalProbeID, now, now.AddDate(0, 0, -2), time.Minute, []int64{1})
				return err
			})
			if engine == "mariadb" && (len(claims) != 1 || !strings.Contains(claims[0], "idx_probe_delivery_due") || sorts(claims[0])) {
				t.Errorf("claim: %q", claims)
			}
			cleanups := plans(func() error {
				_, err := deliveryStore(db).DeleteFinishedDeliveries(t.Context(), now.AddDate(0, 0, -7))
				return err
			})
			if len(cleanups) != 3 {
				t.Fatalf("%d queries for the cleanup: %q", len(cleanups), cleanups)
			}
			for _, plan := range cleanups {
				if !strings.Contains(plan, "idx_probe_delivery_status") || sorts(plan) {
					t.Errorf("cleanup: %s", plan)
				}
			}
			p.record(t, domain.StatusDown)
			if dropped := plans(func() error { p.record(t, domain.StatusDown); return nil }); engine == "sqlite" {
				if len(dropped) == 0 {
					t.Fatal("no check asked for dropped alerts")
				}
				for _, plan := range dropped {
					if !strings.Contains(plan, "idx_probe_delivery_alert") {
						t.Errorf("dropped alerts: %s", plan)
					}
				}
			}
		})
	}
}

func TestDeliveryQueueCleanupMigration(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			for _, direction := range []string{"down", "up", "up"} {
				if err := runEngineMigration(t, f.db, engine, deliveryQueueCleanup(engine), direction); err != nil {
					t.Fatalf("%s: %v", direction, err)
				}
			}
			if _, err := deliveryStore(f.db).OldestDueDelivery(t.Context(), domain.LocalProbeID, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
