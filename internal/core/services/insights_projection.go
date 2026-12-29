package services

import (
	"context"
	"sort"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// insightsProjectionReader supplies the batched overall read model. Both methods
// are one query per id chunk. A nil reader leaves Insights on the heartbeat path.
type insightsProjectionReader interface {
	ListProjectionVersions(ctx context.Context, monitorIDs []int64) (map[int64]int64, error)
	ListHealthHistoryForMonitors(ctx context.Context, monitorIDs []int64, from, to time.Time) (map[int64][]domain.MonitorHealthInterval, error)
}

// SetProjectionReader invalidates Insights when overall versions change and
// ranks monitors that have overall history by that history. Optional.
func (s *InsightsService) SetProjectionReader(r insightsProjectionReader) {
	s.projections = r
}

// overallRow ranks a monitor by policy durations. It needs nothing from the
// heartbeat path: every measured field comes from the intervals. Latency stays
// empty, because an overall ranking must not average pings from different
// vantage points. It returns false when the intervals say nothing about the
// window, and the heartbeat path has to answer.
func overallRow(m *domain.Monitor, intervals []domain.MonitorHealthInterval, from, to time.Time) (InsightsRow, bool) {
	row := insightsRowOf(m)
	if len(intervals) == 0 {
		return row, false
	}
	from, to = from.UTC(), to.UTC()
	if !from.Before(to) {
		return row, false
	}
	ordered := append([]domain.MonitorHealthInterval(nil), intervals...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].From.Equal(ordered[j].From) {
			return ordered[i].To.Before(ordered[j].To)
		}
		return ordered[i].From.Before(ordered[j].From)
	})

	var durations domain.HealthDurations
	var covered time.Duration
	var previous domain.Status
	var havePrevious bool
	// A failure run is a contiguous stretch of PENDING/DOWN intervals, as on
	// the heartbeat path. The projection stores one row per minute bucket, so
	// counting DOWN rows would count every minute of one outage.
	var previousEnd, runStart time.Time
	inRun, runCounted := false, false
	outages, flaps := 0, 0
	flapFrom := to.Add(-reliabilityFlapWindow)
	if flapFrom.Before(from) {
		flapFrom = from
	}
	for _, interval := range ordered {
		start, end := interval.From.UTC(), interval.To.UTC()
		if end.IsZero() || end.After(to) {
			end = to
		}
		clipped := start
		if clipped.Before(from) {
			clipped = from
		}
		if clipped.Before(end) {
			dur := end.Sub(clipped)
			covered += dur
			switch interval.Status {
			case domain.StatusUp:
				durations.Up += dur
			case domain.StatusDown:
				durations.Down += dur
			case domain.StatusPending:
				durations.Pending += dur
			case domain.StatusMaintenance:
				durations.Maintenance += dur
			default:
				durations.Unknown += dur
			}
		}
		if interval.Status == domain.StatusDown || interval.Status == domain.StatusPending {
			if !inRun || start.After(previousEnd) {
				inRun, runCounted, runStart = true, false, start
			}
			// Count the run once, when it first reaches DOWN, and only if it
			// began inside the window (an open outage is not a new one).
			if interval.Status == domain.StatusDown && !runCounted {
				runCounted = true
				if !runStart.Before(from) && runStart.Before(to) {
					outages++
				}
			}
		} else {
			inRun = false
		}
		if end.After(previousEnd) {
			previousEnd = end
		}
		if havePrevious && previous != interval.Status {
			change := start
			if !change.Before(flapFrom) && change.Before(to) && confirmedFlip(previous, interval.Status) {
				flaps++
			}
		}
		previous = interval.Status
		havePrevious = true
	}
	if covered == 0 {
		return row, false
	}
	if gap := to.Sub(from) - covered; gap > 0 {
		durations.Unknown += gap
	}
	coverage, err := CalculateHealthCoverage(durations)
	if err != nil {
		return row, false
	}
	row.AvailabilityPercent = coverage.UptimePercent
	row.DowntimeSeconds = int64(durations.Down / time.Second)
	if coverage.CoveragePercent != nil {
		row.CoveragePercent = *coverage.CoveragePercent
	}
	row.OutageCount = outages
	row.FlapCount = flaps
	row.Qualification = QualificationInsufficient
	if coverage.Known > 0 && coverage.CoveragePercent != nil && *coverage.CoveragePercent >= MinCoverageToQualify*100 {
		row.Qualification = QualificationQualified
	}
	return row, true
}

func confirmedFlip(previous, current domain.Status) bool {
	return (previous == domain.StatusUp && current == domain.StatusDown) ||
		(previous == domain.StatusDown && current == domain.StatusUp)
}
