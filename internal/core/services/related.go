package services

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

const relatedLimit = 20
const relatedOverlap = 5 * time.Minute

// relatedReaders is how many monitors one call reads at the same time.
const relatedReaders = 4

// RelatedFailure is an overlap between visible monitors. It is not a cause.
type RelatedFailure struct {
	MonitorID      int64 `json:"monitor_id"`
	OverlapSeconds int64 `json:"overlap_seconds"`
}

// RelatedFailures lists visible monitors whose down evidence overlaps the target.
type RelatedFailures struct {
	MonitorID int64     `json:"monitor_id"`
	AsOf      time.Time `json:"as_of"`
	Window    struct {
		From time.Time `json:"from"`
		To   time.Time `json:"to"`
	} `json:"window"`
	Relation  string           `json:"relation"`
	Failures  []RelatedFailure `json:"failures"`
	Truncated bool             `json:"truncated"`
}

// Related returns at most 20 visible monitors with down evidence overlapping the target.
// It examines at most 100 visible monitors and their newest 100 status changes.
// Truncated says that something was left out.
func (s *InvestigationService) Related(ctx context.Context, access *AccessService, userID, id int64, from, to string, now time.Time) (*RelatedFailures, error) {
	if access == nil {
		return nil, domain.ErrValidation
	}
	ids, more, err := s.scanMonitorIDs(ctx, access, userID)
	if err != nil {
		return nil, err
	}
	now = now.UTC()
	start, end, err := investigationWindow(from, to, now)
	if err != nil || id < 1 {
		return nil, domain.ErrValidation
	}
	ctx = WithLiveAccess(ctx)
	if err := s.health.denyIfHidden(ctx, userID, id); err != nil {
		return nil, err
	}
	out := &RelatedFailures{MonitorID: id, AsOf: now, Relation: "time_overlap", Failures: []RelatedFailure{}, Truncated: more}
	out.Window.From, out.Window.To = start, end
	targetDown, partial, err := s.downPeriods(ctx, id, start, end)
	if err != nil {
		return nil, err
	}
	if len(targetDown) == 0 {
		// Nothing can overlap, so the other monitors need no reading.
		out.Truncated = partial
		return out, nil
	}
	out.Truncated = out.Truncated || partial

	others := slices.DeleteFunc(ids, func(other int64) bool { return other == id })
	found := make([]RelatedFailure, len(others))
	partials := make([]bool, len(others))
	readCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var reads sync.WaitGroup
	for worker := range relatedReaders {
		reads.Go(func() {
			for i := worker; i < len(others) && readCtx.Err() == nil; i += relatedReaders {
				down, partial, err := s.downPeriods(readCtx, others[i], start, end)
				if err != nil {
					cancel(err)
					return
				}
				partials[i] = partial
				found[i] = RelatedFailure{MonitorID: others[i], OverlapSeconds: overlapSeconds(targetDown, down)}
			}
		})
	}
	reads.Wait()
	if err := context.Cause(readCtx); err != nil {
		return nil, err
	}
	for i, failure := range found {
		out.Truncated = out.Truncated || partials[i]
		if failure.OverlapSeconds == 0 {
			continue
		}
		if len(out.Failures) == relatedLimit {
			out.Truncated = true
			break
		}
		out.Failures = append(out.Failures, failure)
	}
	return out, nil
}

type span struct{ from, to time.Time }

func downSpans(observations []InvestigationObservation) []span {
	out := make([]span, 0)
	for _, observation := range observations {
		if observation.Status != "down" {
			continue
		}
		end := observation.Time.Add(time.Second)
		if observation.End != nil {
			end = *observation.End
		}
		if end.After(observation.Time) {
			out = append(out, span{from: observation.Time, to: end})
		}
	}
	return out
}

func overlapSeconds(left, right []span) int64 {
	var best int64
	for _, a := range left {
		for _, b := range right {
			from, to := a.from, a.to
			if b.from.After(from) {
				from = b.from
			}
			if b.to.Before(to) {
				to = b.to
			}
			if seconds := int64(to.Sub(from).Seconds()); seconds > best {
				best = seconds
			}
			if a.from.Sub(b.from).Abs() <= relatedOverlap && best == 0 {
				best = 1
			}
		}
	}
	return best
}
