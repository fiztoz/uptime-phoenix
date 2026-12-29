package services

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// changeBeats answers like the repositories: newest first, inside the window.
type changeBeats map[int64][]*domain.Heartbeat

func (b changeBeats) read(id int64, from, to time.Time, limit int, important bool) []*domain.Heartbeat {
	var out []*domain.Heartbeat
	for _, beat := range slices.Backward(b[id]) {
		if beat.Time.Before(from) || beat.Time.After(to) || important && !beat.Important {
			continue
		}
		if out = append(out, beat); len(out) == limit {
			break
		}
	}
	return out
}

func (b changeBeats) ListRecentByMonitor(_ context.Context, id int64, from, to time.Time, limit int) ([]*domain.Heartbeat, error) {
	return b.read(id, from, to, limit, false), nil
}

func (b changeBeats) ListRecentImportantByMonitor(_ context.Context, id int64, from, to time.Time, limit int) ([]*domain.Heartbeat, error) {
	return b.read(id, from, to, limit, true), nil
}

// minuteChecks returns one check a minute. A status holds until the next entry.
func minuteChecks(start time.Time, minutes int, changes map[int]domain.Status) []*domain.Heartbeat {
	out := make([]*domain.Heartbeat, 0, minutes)
	status := domain.StatusUp
	for i := range minutes {
		next, changed := changes[i]
		if changed {
			status = next
		}
		out = append(out, &domain.Heartbeat{ID: int64(i + 1), Time: start.Add(time.Duration(i) * time.Minute), Status: status, Important: changed})
	}
	return out
}

func changesFixture(t *testing.T, beats changeBeats) *InvestigationService {
	t.Helper()
	set := &domain.MonitorProbeAssignments{Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID}}}
	monitors, sets, allow := map[int64]*domain.Monitor{}, map[int64]*domain.MonitorProbeAssignments{}, map[int64]bool{}
	for id := range beats {
		monitors[id], sets[id], allow[id] = &domain.Monitor{ID: id, Active: true}, set, true
	}
	health := NewMonitorHealthService(healthMonitorRepo{monitors: monitors}, healthAssignmentRepo{sets: sets}, nil, healthAccess{allow: allow})
	return NewInvestigationService(health, beats, &timelineAlerts{fakeAlertRepo: fakeAlertRepo{}}, timelineMaintenance{})
}

// A day has 1440 checks. An outage in the morning must not hide behind the
// newest 100 of them.
func TestTimelineCoversTheWholeWindowOfALocalMonitor(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	start := now.Add(-24 * time.Hour)
	flapping := map[int]domain.Status{}
	for i := range 150 {
		flapping[600+i] = []domain.Status{domain.StatusDown, domain.StatusUp}[i%2]
	}
	svc := changesFixture(t, changeBeats{
		1: minuteChecks(start, 1440, map[int]domain.Status{60: domain.StatusDown, 75: domain.StatusUp}),
		2: minuteChecks(start, 1440, nil),
		3: minuteChecks(start, 1440, flapping),
	})
	read := func(id int64) (*MonitorTimeline, string) {
		t.Helper()
		out, err := svc.Timeline(t.Context(), 4, id, "", "", now)
		if err != nil {
			t.Fatal(err)
		}
		lines := make([]string, 0, len(out.Events))
		for _, event := range out.Events {
			lines = append(lines, event.Time.Format("15:04 ")+event.Kind)
		}
		return out, strings.Join(lines, ", ")
	}
	out, events := read(1)
	if want := "11:59 observation_up, 13:15 observation_up, 13:00 observation_down"; events != want || out.Truncated || !out.Coverage.Complete {
		t.Fatalf("events %q truncated=%v %+v, want %q", events, out.Truncated, out.Coverage, want)
	}
	if out, events = read(2); events != "11:59 observation_up" || out.Truncated {
		t.Fatalf("a quiet day: %q truncated=%v", events, out.Truncated)
	}
	if out, _ = read(3); len(out.Events) != timelineLimit || !out.Truncated || out.Coverage.Complete {
		t.Fatalf("flapping: %d events truncated=%v", len(out.Events), out.Truncated)
	}
}

func TestRelatedFailuresCoverTheWholeWindow(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	start := now.Add(-24 * time.Hour)
	down, up := domain.StatusDown, domain.StatusUp
	h := newAccessHarness(t)
	admin := h.addUser(t, "admin", true)
	beats, sets := changeBeats{}, map[int64]*domain.MonitorProbeAssignments{}
	set := &domain.MonitorProbeAssignments{Assignments: []domain.ProbeAssignment{{ProbeID: domain.LocalProbeID}}}
	add := func(name string, checks []*domain.Heartbeat) int64 {
		id := h.addMonitor(t, name, nil)
		beats[id], sets[id] = checks, set
		return id
	}
	flapping := map[int]domain.Status{}
	for i := range 150 {
		flapping[1200+i] = []domain.Status{down, up}[i%2]
	}
	target := add("target", minuteChecks(start, 1440, map[int]domain.Status{60: down, 90: up}))
	overlap := add("overlap", minuteChecks(start, 1440, map[int]domain.Status{70: down, 80: up}))
	add("later", minuteChecks(start, 1440, map[int]domain.Status{700: down, 720: up}))
	// Down since the day before: no change inside the window says so.
	long := add("down before the window", minuteChecks(start.Add(-24*time.Hour), 2880, map[int]domain.Status{100: down}))
	// Its last check was down, hours before the target failed. Then it was paused.
	add("paused while down", minuteChecks(start.Add(-24*time.Hour), 1000, map[int]domain.Status{100: down}))
	health := NewMonitorHealthService(h.monitors, healthAssignmentRepo{sets: sets}, nil, h.svc)
	svc := NewInvestigationService(health, beats, &timelineAlerts{fakeAlertRepo: fakeAlertRepo{}}, timelineMaintenance{})
	related := func() (map[int64]int64, bool) {
		t.Helper()
		out, err := svc.Related(t.Context(), h.svc, admin, target, "", "", now)
		if err != nil {
			t.Fatal(err)
		}
		got := map[int64]int64{}
		for _, failure := range out.Failures {
			got[failure.MonitorID] = failure.OverlapSeconds
		}
		return got, out.Truncated
	}
	got, truncated := related()
	if len(got) != 2 || got[overlap] != 600 || got[long] != 1800 || truncated {
		t.Fatalf("related %v truncated=%v, want %d:600 and %d:1800", got, truncated, overlap, long)
	}
	// Only the newest changes of this one are examined, so say that some are missing.
	add("flapping", minuteChecks(start, 1440, flapping))
	if _, truncated = related(); !truncated {
		t.Fatal("a partly examined monitor was reported as complete")
	}
}
