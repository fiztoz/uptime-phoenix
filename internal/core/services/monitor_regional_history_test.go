package services

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type regionalHistoryObsFake struct {
	rows      []domain.RegionalObservation
	err       error
	from, to  time.Time
	probe     string
	listCalls int
}

func (f *regionalHistoryObsFake) AggregateRegionalChart(context.Context, int64, string, time.Time, time.Time, time.Duration, int) ([]ports.LatencyBucket, []ports.StatusRun, error) {
	return nil, nil, f.err
}

func (f *regionalHistoryObsFake) ListObservations(_ context.Context, monitorID int64, probeID string, from, to time.Time) ([]domain.RegionalObservation, error) {
	f.listCalls++
	f.probe = probeID
	f.from, f.to = from, to
	if f.err != nil {
		return nil, f.err
	}
	return f.rows, nil
}

func regionalHistoryService(obs *regionalHistoryObsFake, assignments healthAssignmentRepo, allow map[int64]bool) *MonitorRegionalService {
	health := NewMonitorHealthService(
		healthMonitorRepo{monitors: map[int64]*domain.Monitor{7: {ID: 7, Active: true, Interval: 60, Timeout: 5}}},
		assignments, &healthRegionalRepo{}, healthAccess{allow: allow})
	svc := NewMonitorRegionalService(health, &regionalLabelRepo{})
	svc.SetHistory(obs, assignments)
	return svc
}

func TestMonitorRegionalHistoryRelationship(t *testing.T) {
	now := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	from, to := now.Add(-time.Hour), now
	rows := []domain.RegionalObservation{{ID: 1, MonitorID: 7, ProbeID: "11111111-1111-4111-8111-111111111111", Status: domain.StatusUp, ObservedAt: now.Add(-time.Minute)}}

	t.Run("CurrentAssignmentIsRelated", func(t *testing.T) {
		obs := &regionalHistoryObsFake{rows: rows}
		svc := regionalHistoryService(obs, healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Assignments: []domain.ProbeAssignment{{ProbeID: "11111111-1111-4111-8111-111111111111", Generation: 1}}}}}, map[int64]bool{7: true})
		got, err := svc.RegionalHistory(context.Background(), 1, 7, "11111111-1111-4111-8111-111111111111", from, to)
		if err != nil || len(got) != 1 {
			t.Fatalf("history: %v %v", got, err)
		}
	})

	t.Run("HistoricalAssignmentIsRelated", func(t *testing.T) {
		obs := &regionalHistoryObsFake{rows: rows}
		svc := regionalHistoryService(obs, healthAssignmentRepo{
			sets:    map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7}},
			history: map[int64][]domain.AssignmentInterval{7: {{ProbeID: "11111111-1111-4111-8111-111111111111", From: now.Add(-2 * time.Hour), To: now.Add(-time.Minute)}}},
		}, map[int64]bool{7: true})
		if _, err := svc.RegionalHistory(context.Background(), 1, 7, "11111111-1111-4111-8111-111111111111", from, to); err != nil {
			t.Fatalf("historical relationship: %v", err)
		}
	})

	t.Run("ClosedHistoryOutsideWindowIsUnrelated", func(t *testing.T) {
		obs := &regionalHistoryObsFake{rows: rows}
		svc := regionalHistoryService(obs, healthAssignmentRepo{
			sets:    map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7}},
			history: map[int64][]domain.AssignmentInterval{7: {{ProbeID: "11111111-1111-4111-8111-111111111111", From: now.Add(-2 * time.Hour), To: now.Add(-90 * time.Minute)}}},
		}, map[int64]bool{7: true})
		if _, err := svc.RegionalHistory(context.Background(), 1, 7, "11111111-1111-4111-8111-111111111111", from, to); !errors.Is(err, ErrProbeNotRelated) {
			t.Fatalf("want ErrProbeNotRelated, got %v", err)
		}
	})

	t.Run("UnrelatedProbeReadsAsMissing", func(t *testing.T) {
		obs := &regionalHistoryObsFake{rows: rows}
		svc := regionalHistoryService(obs, healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Assignments: []domain.ProbeAssignment{{ProbeID: "local", Generation: 1}}}}}, map[int64]bool{7: true})
		if _, err := svc.RegionalHistory(context.Background(), 1, 7, "22222222-2222-4222-8222-222222222222", from, to); !errors.Is(err, ErrProbeNotRelated) {
			t.Fatalf("want ErrProbeNotRelated, got %v", err)
		}
		if obs.listCalls != 0 {
			t.Fatalf("unrelated probe must fail before any evidence read: %d calls", obs.listCalls)
		}
	})

	t.Run("HiddenMonitorStaysNotFound", func(t *testing.T) {
		obs := &regionalHistoryObsFake{rows: rows}
		svc := regionalHistoryService(obs, healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Assignments: []domain.ProbeAssignment{{ProbeID: "local", Generation: 1}}}}}, map[int64]bool{})
		if _, err := svc.RegionalHistory(context.Background(), 1, 7, "local", from, to); !errors.Is(err, domain.ErrNotFound) && !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	})
}

// TestMonitorRegionalHistoryBoundsAreUTC asserts the Location() of the bounds
// the repository receives. An in-memory fake that compares instants cannot
// catch a local-zoned bound: the wall clock rendered into SQL is what shifts.
func TestMonitorRegionalHistoryBoundsAreUTC(t *testing.T) {
	local := time.FixedZone("UTC+7", 7*3600)
	now := time.Date(2026, 9, 27, 12, 0, 0, 0, local)
	obs := &regionalHistoryObsFake{}
	svc := regionalHistoryService(obs, healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Assignments: []domain.ProbeAssignment{{ProbeID: "local", Generation: 1}}}}}, map[int64]bool{7: true})
	if _, err := svc.RegionalHistory(context.Background(), 1, 7, "local", now.Add(-time.Hour), now); err != nil {
		t.Fatal(err)
	}
	if obs.from.Location() != time.UTC || obs.to.Location() != time.UTC {
		t.Fatalf("repository bounds must be UTC, got %v / %v", obs.from.Location(), obs.to.Location())
	}
	if !obs.from.Equal(now.Add(-time.Hour).UTC()) || !obs.to.Equal(now.UTC()) {
		t.Fatalf("bounds shifted: %v / %v", obs.from, obs.to)
	}
}

func TestMonitorRegionalHistoryFailures(t *testing.T) {
	now := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	from, to := now.Add(-time.Hour), now
	assignments := healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Assignments: []domain.ProbeAssignment{{ProbeID: "local", Generation: 1}}}}}

	t.Run("InvalidWindow", func(t *testing.T) {
		svc := regionalHistoryService(&regionalHistoryObsFake{}, assignments, map[int64]bool{7: true})
		if _, err := svc.RegionalHistory(context.Background(), 1, 7, "local", to, from); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("want ErrValidation, got %v", err)
		}
		if _, err := svc.RegionalHistory(context.Background(), 1, 7, "", from, to); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("want ErrValidation for empty probe, got %v", err)
		}
	})

	t.Run("StorageFailureIsNotRelationship", func(t *testing.T) {
		obs := &regionalHistoryObsFake{err: errors.New("boom")}
		svc := regionalHistoryService(obs, assignments, map[int64]bool{7: true})
		if _, err := svc.RegionalHistory(context.Background(), 1, 7, "local", from, to); err == nil || errors.Is(err, ErrProbeNotRelated) {
			t.Fatalf("storage failure must propagate, got %v", err)
		}
	})

	t.Run("UnwiredHistoryStaysInternal", func(t *testing.T) {
		svc := NewMonitorRegionalService(NewMonitorHealthService(healthMonitorRepo{monitors: map[int64]*domain.Monitor{7: {ID: 7}}}, assignments, &healthRegionalRepo{}, healthAccess{allow: map[int64]bool{7: true}}), &regionalLabelRepo{})
		if _, err := svc.RegionalHistory(context.Background(), 1, 7, "local", from, to); !errors.Is(err, domain.ErrInternal) {
			t.Fatalf("want ErrInternal, got %v", err)
		}
	})
}

func TestMonitorRegionalOverallHistory(t *testing.T) {
	from := time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	remote := "11111111-1111-4111-8111-111111111111"

	t.Run("LocalOnlyPreservesMeasuredStream", func(t *testing.T) {
		svc := regionalHistoryService(&regionalHistoryObsFake{}, healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Revision: 3, HealthPolicy: domain.HealthPolicyAnyDown, Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID, Generation: 1}}}}}, map[int64]bool{7: true})
		got, err := svc.OverallHistory(context.Background(), 1, 7, from, to)
		if err != nil || !got.LocalOnly || len(got.Rows) != 0 {
			t.Fatalf("local-only must stay measured: %+v %v", got, err)
		}
	})

	t.Run("LocalOnlySkipsFreshnessWindowValidation", func(t *testing.T) {
		monitors := healthMonitorRepo{monitors: map[int64]*domain.Monitor{
			7: {ID: 7, Active: true, Interval: 0, RetryInterval: -1, Timeout: 5},
		}}
		assignments := healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{
			7: {MonitorID: 7, Revision: 1, HealthPolicy: domain.HealthPolicyAnyDown, Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID, Generation: 1}}},
		}}
		health := NewMonitorHealthService(monitors, assignments, &healthRegionalRepo{}, healthAccess{allow: map[int64]bool{7: true}})
		svc := NewMonitorRegionalService(health, &regionalLabelRepo{})
		svc.SetHistory(&regionalHistoryObsFake{}, assignments)

		got, err := svc.OverallHistory(context.Background(), 1, 7, from, to)
		if err != nil {
			t.Fatalf("local-only with invalid timing must not fail: %v", err)
		}
		if !got.LocalOnly {
			t.Fatalf("expected LocalOnly: true, got: %+v", got)
		}
	})

	t.Run("LegacyMonitorReadsAsLocal", func(t *testing.T) {
		svc := regionalHistoryService(&regionalHistoryObsFake{}, healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7}}}, map[int64]bool{7: true})
		got, err := svc.OverallHistory(context.Background(), 1, 7, from, to)
		if err != nil || !got.LocalOnly {
			t.Fatalf("legacy monitor must read as local: %+v %v", got, err)
		}
	})

	t.Run("RemoteMemberServesOverallSegments", func(t *testing.T) {
		assignments := healthAssignmentRepo{
			sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Revision: 3, HealthPolicy: domain.HealthPolicyAnyDown, Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID, Generation: 1}, {ProbeID: remote, Generation: 1}}}},
			history: map[int64][]domain.AssignmentInterval{7: {
				{ProbeID: domain.LocalProbeID, From: from, To: to, Policy: domain.HealthPolicyAnyDown, Revision: 3},
				{ProbeID: remote, From: from, To: to, Policy: domain.HealthPolicyAnyDown, Revision: 3},
			}},
		}
		region := &healthRegionalRepo{observations: map[int64][]domain.RegionalObservation{7: {
			{MonitorID: 7, ProbeID: remote, Status: domain.StatusUp, ObservedAt: from.Add(time.Minute), ReceivedAt: from.Add(time.Minute), AssignmentGeneration: 1, ConfigRevision: 1, Seq: 1, StreamID: "s"},
		}}}
		health := NewMonitorHealthService(healthMonitorRepo{monitors: map[int64]*domain.Monitor{7: {ID: 7, Active: true, Interval: 60, Timeout: 5}}}, assignments, region, healthAccess{allow: map[int64]bool{7: true}})
		svc := NewMonitorRegionalService(health, &regionalLabelRepo{})
		svc.SetHistory(&regionalHistoryObsFake{}, assignments)

		got, err := svc.OverallHistory(context.Background(), 1, 7, from, to)
		if err != nil {
			t.Fatal(err)
		}
		if got.LocalOnly {
			t.Fatal("a remote member must switch the stream to overall")
		}
		if len(got.Rows) != len(got.Intervals) || len(got.Rows) == 0 {
			t.Fatalf("rows must mirror the policy intervals: %+v", got)
		}
		for i, row := range got.Rows {
			if row.From != got.Intervals[i].From || row.Status != got.Intervals[i].Status || row.Reason != got.Intervals[i].Reason {
				t.Fatalf("row %d drifted from its interval: %+v vs %+v", i, row, got.Intervals[i])
			}
			if i > 0 && row.Important != (row.Status != got.Rows[i-1].Status) {
				t.Fatalf("row %d importance must mark status changes: %+v", i, row)
			}
		}
	})

	t.Run("DownSegmentsNameTheFailingRegion", func(t *testing.T) {
		assignments := healthAssignmentRepo{
			sets:    map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Revision: 3, HealthPolicy: domain.HealthPolicyAnyDown, Assignments: []domain.ProbeAssignment{{ProbeID: remote, Generation: 1}}}},
			history: map[int64][]domain.AssignmentInterval{7: {{ProbeID: remote, Generation: 1, From: from, To: to, Policy: domain.HealthPolicyAnyDown, Revision: 3}}},
		}
		region := &healthRegionalRepo{observations: map[int64][]domain.RegionalObservation{7: {
			{MonitorID: 7, ProbeID: remote, Status: domain.StatusDown, Message: "unexpected status code: 503\n\nResponse body:\n<html>", ObservedAt: from, AssignmentGeneration: 1, Seq: 1, StreamID: "s"},
		}}}
		health := NewMonitorHealthService(healthMonitorRepo{monitors: map[int64]*domain.Monitor{7: {ID: 7, Active: true, Interval: 60, Timeout: 5}}}, assignments, region, healthAccess{allow: map[int64]bool{7: true}})
		for _, tc := range []struct {
			labels *regionalLabelRepo
			name   string
		}{{&regionalLabelRepo{}, "safe region"}, {&regionalLabelRepo{err: ports.ErrNotFound}, ""}} {
			got, err := NewMonitorRegionalService(health, tc.labels).OverallHistory(context.Background(), 1, 7, from, to)
			if err != nil || len(got.Rows) == 0 || got.Rows[0].Status != domain.StatusDown {
				t.Fatalf("%+v %v", got, err)
			}
			want := OverallFailingRegion{ProbeID: remote, Name: tc.name, Message: "unexpected status code: 503"}
			if len(got.Rows[0].Failing) != 1 || got.Rows[0].Failing[0] != want {
				t.Fatalf("got %+v, want %+v", got.Rows[0].Failing, want)
			}
			for _, row := range got.Rows[1:] {
				if len(row.Failing) != 0 {
					t.Fatalf("%s row names a failing region: %+v", row.Status, row)
				}
			}
		}
	})

	t.Run("HistoryBoundsAreUTC", func(t *testing.T) {
		// healthAssignmentRepo.ListHistory rejects non-UTC bounds outright, so a
		// local-zoned input that reached storage would fail here.
		local := time.FixedZone("UTC+7", 7*3600)
		at := time.Date(2026, 9, 27, 12, 0, 0, 0, local)
		svc := regionalHistoryService(&regionalHistoryObsFake{}, healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Revision: 3, HealthPolicy: domain.HealthPolicyAnyDown, Assignments: []domain.ProbeAssignment{{ProbeID: remote, Generation: 1}}}}}, map[int64]bool{7: true})
		if _, err := svc.OverallHistory(context.Background(), 1, 7, at.Add(-time.Hour), at); err != nil {
			t.Fatalf("bounds must be normalized to UTC before storage: %v", err)
		}
	})

	t.Run("HiddenMonitorStaysNotFound", func(t *testing.T) {
		svc := regionalHistoryService(&regionalHistoryObsFake{}, healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Revision: 3, HealthPolicy: domain.HealthPolicyAnyDown, Assignments: []domain.ProbeAssignment{{ProbeID: remote, Generation: 1}}}}}, map[int64]bool{})
		if _, err := svc.OverallHistory(context.Background(), 1, 7, from, to); !errors.Is(err, domain.ErrNotFound) && !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	})
}

// TestMonitorRegionalOverallHistoryStartsAtMonitorCreation pins GitHub #194:
// the 24h window used to start a day before a new monitor existed, and the
// reconstruction back-filled that time with an UNKNOWN interval that read as
// a real outage of knowledge. The overall stream starts at creation instead.
func TestMonitorRegionalOverallHistoryStartsAtMonitorCreation(t *testing.T) {
	to := time.Date(2026, 11, 2, 13, 38, 0, 0, time.UTC)
	from := to.Add(-24 * time.Hour)
	// Stored as UTC wall clock but handed back in a local zone: the clamp
	// must normalize it (AGENTS.md rule 6).
	created := time.Date(2026, 11, 2, 4, 33, 0, 0, time.UTC).In(time.FixedZone("ICT", 7*3600))
	remote := "11111111-1111-4111-8111-111111111111"
	service := func(created time.Time) *MonitorRegionalService {
		assignments := healthAssignmentRepo{
			sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Revision: 1, HealthPolicy: domain.HealthPolicyAnyDown, Assignments: []domain.ProbeAssignment{{ProbeID: remote, Generation: 1}}}},
			history: map[int64][]domain.AssignmentInterval{7: {
				{ProbeID: remote, From: created.UTC(), Policy: domain.HealthPolicyAnyDown, Revision: 1, Generation: 1},
			}},
		}
		region := &healthRegionalRepo{observations: map[int64][]domain.RegionalObservation{7: {
			{MonitorID: 7, ProbeID: remote, Status: domain.StatusUp, ObservedAt: created.UTC().Add(10 * time.Second), ReceivedAt: created.UTC().Add(10 * time.Second), AssignmentGeneration: 1, ConfigRevision: 1, Seq: 1, StreamID: "s"},
		}}}
		monitors := healthMonitorRepo{monitors: map[int64]*domain.Monitor{7: {ID: 7, Active: true, Interval: 60, Timeout: 5, CreatedAt: created}}}
		health := NewMonitorHealthService(monitors, assignments, region, healthAccess{allow: map[int64]bool{7: true}})
		return NewMonitorRegionalService(health, &regionalLabelRepo{})
	}

	got, err := service(created).OverallHistory(context.Background(), 1, 7, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if got.LocalOnly || len(got.Rows) == 0 {
		t.Fatalf("want overall rows, got %+v", got)
	}
	if !got.Rows[0].From.Equal(created) || got.Rows[0].From.Location() != time.UTC {
		t.Fatalf("overall stream must start at creation %v (UTC), got %v", created.UTC(), got.Rows[0].From)
	}
	for _, iv := range got.Intervals {
		if iv.From.Before(created) {
			t.Fatalf("interval before the monitor existed: %+v", iv)
		}
		if iv.Reason == "missing_assignment_history" {
			t.Fatalf("time before the monitor existed must not read as UNKNOWN: %+v", iv)
		}
	}

	t.Run("OlderMonitorKeepsTheFullWindow", func(t *testing.T) {
		got, err := service(from.Add(-time.Hour)).OverallHistory(context.Background(), 1, 7, from, to)
		if err != nil || len(got.Rows) == 0 || !got.Rows[0].From.Equal(from) {
			t.Fatalf("a monitor older than the window keeps its start: %+v %v", got, err)
		}
	})

	t.Run("MonitorCreatedAfterTheWindowHasNoRows", func(t *testing.T) {
		got, err := service(to.Add(time.Minute)).OverallHistory(context.Background(), 1, 7, from, to)
		if err != nil || got.LocalOnly || len(got.Rows) != 0 {
			t.Fatalf("want an empty overall stream, got %+v %v", got, err)
		}
	})
}

// failingHistoryAssignments makes overall reconstruction fail by failing the
// assignment-history read it depends on.
type failingHistoryAssignments struct{ healthAssignmentRepo }

func (failingHistoryAssignments) ListHistory(context.Context, int64, time.Time, time.Time) ([]domain.AssignmentInterval, error) {
	return nil, errors.New("context canceled")
}

// TestMonitorRegionalOverallHistoryLocalOnlySkipsReconstruction pins GitHub
// #193: a local-only monitor serves its measured rows, so a failed overall
// reconstruction (which it never needs) must not fail its history request.
func TestMonitorRegionalOverallHistoryLocalOnlySkipsReconstruction(t *testing.T) {
	from := time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	monitors := healthMonitorRepo{monitors: map[int64]*domain.Monitor{7: {ID: 7, Active: true, Interval: 60, Timeout: 5}}}
	set := func(probeID string) failingHistoryAssignments {
		return failingHistoryAssignments{healthAssignmentRepo{sets: map[int64]*domain.MonitorProbeAssignments{7: {
			MonitorID: 7, Revision: 3, HealthPolicy: domain.HealthPolicyAnyDown,
			Assignments: []domain.ProbeAssignment{{ProbeID: probeID, Generation: 1}},
		}}}}
	}
	service := func(assignments failingHistoryAssignments, allow map[int64]bool) *MonitorRegionalService {
		health := NewMonitorHealthService(monitors, assignments, &healthRegionalRepo{}, healthAccess{allow: allow})
		return NewMonitorRegionalService(health, &regionalLabelRepo{})
	}

	got, err := service(set(domain.LocalProbeID), map[int64]bool{7: true}).OverallHistory(context.Background(), 1, 7, from, to)
	if err != nil || got == nil || !got.LocalOnly {
		t.Fatalf("local-only monitor must not depend on overall reconstruction: %+v %v", got, err)
	}

	t.Run("RemoteMemberStillReportsTheFailure", func(t *testing.T) {
		svc := service(set("11111111-1111-4111-8111-111111111111"), map[int64]bool{7: true})
		if _, err := svc.OverallHistory(context.Background(), 1, 7, from, to); err == nil {
			t.Fatal("an overall monitor's reconstruction failure must surface, not read as local")
		}
	})

	t.Run("HiddenLocalMonitorStaysNotFound", func(t *testing.T) {
		svc := service(set(domain.LocalProbeID), map[int64]bool{})
		if _, err := svc.OverallHistory(context.Background(), 1, 7, from, to); !errors.Is(err, domain.ErrNotFound) && !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	})
}

// The limit only selects how many of the newest status changes are explained.
// No value of it may size memory or stop the answer.
func TestOverallStatusHistoryLimit(t *testing.T) {
	const probe = "11111111-1111-4111-8111-111111111111"
	to := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	from := to.Add(-10 * time.Minute)
	sample := func(id int64, minute int, status domain.Status) domain.RegionalObservation {
		return domain.RegionalObservation{ID: id, MonitorID: 7, ProbeID: probe, AssignmentGeneration: 1, Status: status, ObservedAt: from.Add(time.Duration(minute) * time.Minute)}
	}
	assignments := healthAssignmentRepo{
		sets: map[int64]*domain.MonitorProbeAssignments{7: {MonitorID: 7, Revision: 1, HealthPolicy: domain.HealthPolicyAnyDown,
			Assignments: []domain.ProbeAssignment{{ProbeID: probe, Generation: 1}}}},
		history: map[int64][]domain.AssignmentInterval{7: {{ProbeID: probe, Generation: 1, Revision: 1, Policy: domain.HealthPolicyAnyDown, From: from.Add(-time.Hour)}}},
	}
	health := NewMonitorHealthService(
		healthMonitorRepo{monitors: map[int64]*domain.Monitor{7: {ID: 7, Active: true, Interval: 300, Timeout: 5}}},
		assignments,
		&healthRegionalRepo{observations: map[int64][]domain.RegionalObservation{7: {
			sample(1, 0, domain.StatusUp), sample(2, 3, domain.StatusDown), sample(3, 6, domain.StatusUp),
		}}},
		healthAccess{allow: map[int64]bool{7: true}})
	svc := NewMonitorRegionalService(health, &regionalLabelRepo{})

	all := []domain.Status{domain.StatusUp, domain.StatusDown, domain.StatusUp}
	for _, tc := range []struct {
		limit int
		want  []domain.Status
	}{
		{math.MinInt, nil}, {-1, nil}, {0, nil}, {1, all[2:]}, {2, all[1:]}, {3, all}, {math.MaxInt, all},
	} {
		got, err := svc.OverallStatusHistory(context.Background(), 1, 7, from, to, tc.limit)
		if err != nil {
			t.Fatalf("limit %d: %v", tc.limit, err)
		}
		var statuses []domain.Status
		for _, row := range got.Rows {
			statuses = append(statuses, row.Status)
		}
		if !slices.Equal(statuses, tc.want) {
			t.Errorf("limit %d: rows %v, want %v", tc.limit, statuses, tc.want)
		}
		if got.Rows == nil || len(got.Intervals) != len(all) {
			t.Errorf("limit %d: rows nil = %v, %d intervals, want an empty list and %d", tc.limit, got.Rows == nil, len(got.Intervals), len(all))
		}
	}
}
