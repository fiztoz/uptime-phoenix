package repository_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func TestRegionalIncidentLog(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			ctx := t.Context()
			log := repository.NewRegionalCommitStore(f.db)
			monitorID, other := f.monitor(t), f.monitor(t)
			remote := f.remote(t, probeRegistryID1, "asia")
			for _, id := range []int64{monitorID, other} {
				if _, err := f.assignments.InitializeLocal(ctx, id); err != nil {
					t.Fatal(err)
				}
				if _, err := f.assignments.Replace(ctx, id, 1, []string{"local", remote.ID}, domain.HealthPolicyAnyDown); err != nil {
					t.Fatal(err)
				}
			}
			base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second).Add(123457 * time.Microsecond)
			var seq int64
			check := func(monitor int64, status domain.Status, message string, at time.Time, incident *domain.RegionalIncident) {
				t.Helper()
				seq++
				down := 0
				if status == domain.StatusDown {
					down = 1
				}
				obs := regionalSample(monitor, remote.ID, remoteStreamID, 1, seq, status, down, at)
				obs.Message = message
				if err := f.commits.Commit(ctx, domain.RegionalCommit{Observation: obs, State: stateFrom(obs), Incident: incident}); err != nil {
					t.Fatal(err)
				}
			}
			open := func(monitor int64, message string, at time.Time) *domain.RegionalIncident {
				t.Helper()
				incident := availabilityIncident(uuid.NewString(), monitor, remote.ID, at)
				incident.Reason = message
				check(monitor, domain.StatusDown, message, at, incident)
				return incident
			}
			resolve := func(incident *domain.RegionalIncident, at time.Time) *domain.RegionalIncident {
				t.Helper()
				next := *incident
				next.Status, next.TransitionVersion, next.ResolvedAt, next.Reason = domain.AlertStatusResolved, 2, &at, "http check UP"
				check(incident.MonitorID, domain.StatusUp, "http check UP", at, &next)
				return &next
			}
			first := resolve(open(monitorID, "timeout", base), base.Add(time.Minute))
			second := resolve(open(monitorID, "redirect failed", base.Add(2*time.Minute)), base.Add(3*time.Minute))
			third := resolve(open(monitorID, "status 503", base.Add(4*time.Minute)), base.Add(5*time.Minute))
			current := open(monitorID, "refused", base.Add(6*time.Minute))
			elsewhere := resolve(open(other, "other monitor", base), base.Add(time.Minute))
			// Local incidents belong to the normal alert list.
			localObs := regionalSample(monitorID, "local", localStreamID, 1, 1, domain.StatusDown, 1, base)
			if err := f.commits.Commit(ctx, domain.RegionalCommit{Observation: localObs, State: stateFrom(localObs), Incident: availabilityIncident(incidentLocalID, monitorID, "local", base)}); err != nil {
				t.Fatal(err)
			}

			expect := func(limit, total int, want ...*domain.RegionalIncident) []domain.RegionalIncidentRecord {
				t.Helper()
				got, resolved, err := log.RecentIncidents(ctx, monitorID, limit)
				if err != nil || resolved != total || len(got) != len(want) {
					t.Fatalf("limit %d: %d incidents, %d resolved, %v; want %d and %d", limit, len(got), resolved, err, len(want), total)
				}
				for i := range want {
					if got[i].SourceAlertID != want[i].SourceAlertID {
						t.Fatalf("limit %d: row %d started %s, want %s", limit, i, got[i].StartedAt, want[i].StartedAt)
					}
				}
				return got
			}
			rows := expect(2, 3, current, third, second)
			for i, cause := range []string{"refused", "status 503", "redirect failed"} {
				if rows[i].Cause != cause {
					t.Fatalf("row %d cause %q, want the check that opened it: %q", i, rows[i].Cause, cause)
				}
			}
			if rows[1].Reason != "http check UP" {
				t.Fatalf("reason %q lost the latest check", rows[1].Reason)
			}
			expect(10, 3, current, third, second, first)

			now := time.Now().UTC()
			if err := log.DismissIncident(ctx, monitorID, current.SourceAlertID, now); !errors.Is(err, ports.ErrConflict) {
				t.Fatalf("removed an open incident: %v", err)
			}
			for _, id := range []string{elsewhere.SourceAlertID, incidentLocalID, uuid.NewString()} {
				if err := log.DismissIncident(ctx, monitorID, id, now); !errors.Is(err, ports.ErrNotFound) {
					t.Fatalf("removed an incident this list does not have: %v", err)
				}
			}
			for range 2 { // A second click changes nothing.
				if err := log.DismissIncident(ctx, monitorID, second.SourceAlertID, now); err != nil {
					t.Fatal(err)
				}
			}
			expect(10, 2, current, third, first)
			listed, err := f.incidents.ListIncidentsByMonitor(ctx, monitorID)
			if err != nil || len(listed) != 4 { // three remote ones and the local one
				t.Fatalf("the older list still has the removed incident: %d %v", len(listed), err)
			}
			// The probe can send a removed incident again after a reconnect.
			again := *second
			if err := f.incidents.PutIncident(ctx, &again); err != nil {
				t.Fatalf("a removed incident broke the probe's stream: %v", err)
			}
			expect(10, 2, current, third, first)

			if n, err := log.DismissResolved(ctx, monitorID, now); err != nil || n != 2 {
				t.Fatalf("removed %d resolved incidents, %v; want 2", n, err)
			}
			expect(10, 0, current)
			if n, err := log.DismissResolved(ctx, monitorID, now); err != nil || n != 0 {
				t.Fatalf("removed %d again, %v", n, err)
			}
			if got, total, err := log.RecentIncidents(ctx, other, 10); err != nil || total != 1 || len(got) != 1 {
				t.Fatalf("another monitor lost its incidents: %d %d %v", len(got), total, err)
			}
			// An incident that was open during the clean-up is listed when it ends.
			resolved := resolve(current, base.Add(7*time.Minute))
			expect(10, 1, resolved)

			// The cause is unknown once the check itself is gone.
			if _, err := f.db.ExecContext(ctx, "DELETE FROM probe_observations"); err != nil {
				t.Fatal(err)
			}
			if rows := expect(10, 1, resolved); rows[0].Cause != "" {
				t.Fatalf("cause %q without its check", rows[0].Cause)
			}
		})
	}
}

func TestOverallStatuses(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			ctx := t.Context()
			store := repository.NewRegionalCommitStore(f.db)
			local, regional, unchecked := f.monitor(t), f.monitor(t), f.monitor(t)
			remote := f.remote(t, probeRegistryID1, "asia")
			for _, id := range []int64{local, regional, unchecked} {
				if _, err := f.assignments.InitializeLocal(ctx, id); err != nil {
					t.Fatal(err)
				}
				if err := store.PutHealthState(ctx, &domain.MonitorHealthState{MonitorID: id, Status: domain.StatusDown, Policy: domain.HealthPolicyAnyDown, ProjectionVersion: 1, AsOf: time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
			}
			for _, id := range []int64{regional, unchecked} {
				if _, err := f.assignments.Replace(ctx, id, 1, []string{"local", remote.ID}, domain.HealthPolicyAnyDown); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.db.ExecContext(ctx, "DELETE FROM monitor_health_state WHERE monitor_id = ?", unchecked); err != nil {
				t.Fatal(err)
			}
			got, err := store.OverallStatuses(ctx, []int64{local, regional, unchecked})
			if err != nil || len(got) != 2 || got[regional] != domain.StatusDown || got[unchecked] != domain.StatusUnknown {
				t.Fatalf("statuses %v %v; want only the monitors checked from a remote region", got, err)
			}
		})
	}
}
