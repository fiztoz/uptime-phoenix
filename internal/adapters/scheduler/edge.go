package scheduler

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// EdgeScheduler executes only accepted edge assignments, with a fixed maximum
// of 32 checks in flight. It never reads mutable hub configuration or sends pages.
type EdgeScheduler struct {
	configs  ports.EdgeConfigReader
	recorder *services.EdgeRecordingService
	checker  func(string) (ports.Checker, bool)
	cron     ports.CronEvaluator
	healthy  atomic.Bool
	revision atomic.Int64
	running  atomic.Bool
}

// NewEdgeScheduler wires real checker adapters to source-owned recording.
func NewEdgeScheduler(configs ports.EdgeConfigReader, recorder *services.EdgeRecordingService, checker func(string) (ports.Checker, bool), cron ports.CronEvaluator) *EdgeScheduler {
	return &EdgeScheduler{configs: configs, recorder: recorder, checker: checker, cron: cron}
}

// Diagnostics reports local execution health independently of hub connectivity.
func (s *EdgeScheduler) Diagnostics() (bool, int64) { return s.healthy.Load(), s.revision.Load() }

type edgeRunningCheck struct {
	assignment domain.EdgeResolvedAssignment
	cancel     context.CancelFunc
}
type edgeCompletedCheck struct {
	id, revision int64 // The newest revision that the check knows.
	next         time.Time
	err          error
}

// edgeNextCheck is when a monitor is due according to the settings of one revision.
type edgeNextCheck struct {
	at       time.Time
	revision int64
}

func runnableEdgeMonitor(m *domain.Monitor) bool { return m != nil && m.Active && m.Interval > 0 }

// Run polls the durable accepted graph and waits for all canceled checks before
// returning. Repeated/concurrent Run calls fail rather than creating duplicate owners.
func (s *EdgeScheduler) Run(ctx context.Context, report func(error)) error {
	return s.RunUntilQuiesced(ctx, nil, report)
}

// RunUntilQuiesced stops admitting checks when quiesce closes, then joins and
// records in-flight work. The caller bounds that grace by canceling ctx.
func (s *EdgeScheduler) RunUntilQuiesced(ctx context.Context, quiesce <-chan struct{}, report func(error)) error {
	if !s.running.CompareAndSwap(false, true) {
		return errors.New("edge scheduler already started")
	}
	runCtx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait(); s.healthy.Store(false) }()
	completed := make(chan edgeCompletedCheck, 32)
	inFlight := make(map[int64]edgeRunningCheck)
	nextRun := make(map[int64]edgeNextCheck)
	failed := make(map[int64]bool)
	var config *domain.EdgeResolvedConfig
	var nextLoad time.Time
	quiescing := false
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-quiesce:
			quiescing = true
			quiesce = nil
			s.healthy.Store(false)
		default:
		}
		if quiescing && len(inFlight) == 0 {
			return nil
		}
		now := time.Now().UTC()
		if !quiescing && !now.Before(nextLoad) {
			loaded, err := s.configs.Load(runCtx)
			nextLoad = now.Add(5 * time.Second)
			if err != nil || loaded == nil {
				s.healthy.Store(false)
				config = nil
				for _, check := range inFlight {
					check.cancel()
				}
				if err != nil && !errors.Is(err, ports.ErrNotFound) && report != nil {
					report(err)
				}
			} else {
				if config == nil || config.Metadata.Revision != loaded.Metadata.Revision {
					for _, check := range inFlight {
						if _, same := sameEdgeCheck(loaded, check.assignment); !same {
							check.cancel()
						}
					}
					// New settings make all monitors due, and one that is overdue keeps its place.
					// But a result that is already stored under them counts, so its monitor waits
					// as usual, for example for a retry.
					planned := make(map[int64]edgeNextCheck, len(loaded.Assignments))
					for _, a := range loaded.Assignments {
						if !runnableEdgeMonitor(a.Monitor) {
							continue
						}
						next, known := nextRun[a.Monitor.ID]
						if config == nil || next.revision != loaded.Metadata.Revision {
							if !known || next.at.After(now) {
								next.at = now
							}
							next.revision = loaded.Metadata.Revision
						}
						planned[a.Monitor.ID] = next
					}
					nextRun = planned
					failed = make(map[int64]bool)
				}
				config = loaded
				s.revision.Store(config.Metadata.Revision)
				s.healthy.Store(len(failed) == 0)
			}
		}
		if !quiescing && config != nil {
			for _, a := range dueEdgeChecks(config, nextRun, now) {
				select {
				case <-quiesce:
					quiescing = true
				default:
				}
				if quiescing || runCtx.Err() != nil {
					break
				}
				if len(inFlight) >= 32 {
					break
				}
				m := a.Monitor
				if _, busy := inFlight[m.ID]; busy {
					continue
				}
				// A check whose result doesn't count is due again, but behind the others.
				nextRun[m.ID] = edgeNextCheck{at: now, revision: config.Metadata.Revision}
				checkCtx, checkCancel := context.WithCancel(runCtx)
				inFlight[m.ID] = edgeRunningCheck{assignment: a, cancel: checkCancel}
				workers.Add(1)
				go func(cfg *domain.EdgeResolvedConfig, assignment domain.EdgeResolvedAssignment) {
					defer workers.Done()
					defer checkCancel()
					done := s.execute(checkCtx, cfg, assignment)
					select {
					case completed <- done:
					case <-runCtx.Done():
					}
				}(config, a)
			}
		}
		select {
		case <-quiesce:
			quiescing = true
			quiesce = nil
			s.healthy.Store(false)
		case <-ctx.Done():
			return ctx.Err()
		case done := <-completed:
			delete(inFlight, done.id)
			if config != nil && done.revision >= config.Metadata.Revision {
				if done.revision > config.Metadata.Revision {
					nextLoad = time.Time{} // No check starts before the scheduler has these settings.
				}
				if !errors.Is(done.err, ports.ErrSettingsChanged) {
					nextRun[done.id] = edgeNextCheck{at: done.next, revision: done.revision}
				}
				if done.err == nil {
					delete(failed, done.id)
				} else if !errors.Is(done.err, context.Canceled) && !errors.Is(done.err, ports.ErrConflict) {
					failed[done.id] = true
				}
				s.healthy.Store(!quiescing && len(failed) == 0)
			}
			if done.err != nil && !errors.Is(done.err, context.Canceled) && !errors.Is(done.err, ports.ErrConflict) {
				if report != nil {
					report(done.err)
				}
			}
		case <-ticker.C:
		}
	}
}

// dueEdgeChecks returns the monitors to check now, the longest due first. In the order of the
// settings, the first monitors could take every free place while many checks time out.
func dueEdgeChecks(config *domain.EdgeResolvedConfig, nextRun map[int64]edgeNextCheck, now time.Time) []domain.EdgeResolvedAssignment {
	var due []domain.EdgeResolvedAssignment
	for _, a := range config.Assignments {
		if runnableEdgeMonitor(a.Monitor) && !now.Before(nextRun[a.Monitor.ID].at) {
			due = append(due, a)
		}
	}
	slices.SortStableFunc(due, func(a, b domain.EdgeResolvedAssignment) int {
		return nextRun[a.Monitor.ID].at.Compare(nextRun[b.Monitor.ID].at)
	})
	return due
}

// sameEdgeCheck finds the assignment of a running check in newer settings. It returns false
// if the monitor is not checked anymore, for example because it is paused, or is checked in
// another way.
func sameEdgeCheck(config *domain.EdgeResolvedConfig, check domain.EdgeResolvedAssignment) (domain.EdgeResolvedAssignment, bool) {
	for _, a := range config.Assignments {
		if a.Monitor == nil || a.Monitor.ID != check.Monitor.ID {
			continue
		}
		if a.Generation != check.Generation {
			break
		}
		started, startedErr := domain.CheckDigest(check.Monitor, check.Proxy)
		current, currentErr := domain.CheckDigest(a.Monitor, a.Proxy)
		return a, startedErr == nil && currentErr == nil && started == current
	}
	return domain.EdgeResolvedAssignment{}, false
}

// record stores the result of a check that started with config. Newer settings can be
// applied during a check. Its result is valid as long as the monitor is still checked in
// the same way, and it is stored under the settings that are active then. Otherwise record
// returns ErrSettingsChanged, and the monitor is due at once.
func (s *EdgeScheduler) record(ctx context.Context, config *domain.EdgeResolvedConfig, assignment domain.EdgeResolvedAssignment, result ports.CheckResult, at time.Time) (domain.RegionalObservation, *domain.Monitor, int64, error) {
	for attempts := 1; ; attempts++ {
		observation, err := s.recorder.Record(ctx, config, assignment, result, at)
		revision := config.Metadata.Revision
		if attempts == 3 || !errors.Is(err, ports.ErrConflict) {
			return observation, assignment.Monitor, revision, err
		}
		current, loadErr := s.configs.Load(ctx)
		if loadErr != nil || current == nil || current.Metadata.Revision == revision {
			return observation, assignment.Monitor, revision, err
		}
		next, same := sameEdgeCheck(current, assignment)
		if !same {
			return observation, assignment.Monitor, current.Metadata.Revision, ports.ErrSettingsChanged
		}
		config, assignment = current, next
	}
}

func (s *EdgeScheduler) execute(ctx context.Context, config *domain.EdgeResolvedConfig, assignment domain.EdgeResolvedAssignment) edgeCompletedCheck {
	m := assignment.Monitor
	done := edgeCompletedCheck{id: m.ID, revision: config.Metadata.Revision}
	interval := time.Duration(m.Interval) * time.Second
	at := time.Now().UTC()
	maintenance, err := services.EdgeMaintenanceActive(config, assignment, s.cron, at)
	result := ports.CheckResult{Status: domain.StatusMaintenance}
	reason := ""
	if err == nil && !maintenance {
		provider, exists := s.checker(m.Type)
		if !exists || provider == nil {
			err = domain.ErrValidation
		} else {
			settings := checkConfigForMonitor(m)
			settings["_proxy"] = proxyCheckConfig(assignment.Proxy)
			timeout := time.Duration(m.Timeout * float64(time.Second))
			if timeout <= 0 {
				timeout = 30 * time.Second
			}
			checkCtx, cancel := context.WithTimeout(ctx, timeout)
			// A remote probe is deployed by the operator into the network it
			// monitors and has no view of monitor ownership, so its checks
			// get the always-blocked floor only (cmd/probe also calls
			// netguard.TrustAllOwners for its deliveries).
			checkCtx = domain.WithOutboundTrust(checkCtx, domain.OutboundTrustProbe)
			var checkErr error
			result, checkErr = provider.Check(checkCtx, settings)
			timedOut := errors.Is(checkCtx.Err(), context.DeadlineExceeded)
			cancel()
			if checkErr != nil {
				result = ports.CheckResult{Status: domain.StatusDown}
			}
			if result.Status == domain.StatusDown {
				if result.Failure.Class == "" && timedOut {
					result.Failure.Class = domain.FailureTimeout
				}
				reason = result.Failure.Text()
			}
			if m.UpsideDown {
				// A failed check is the expected outcome here, not a reason.
				reason = ""
				if result.Status == domain.StatusDown {
					result.Status = domain.StatusUp
				} else if result.Status == domain.StatusUp {
					result.Status = domain.StatusDown
				}
			}
			at = time.Now().UTC()
		}
	}
	if err == nil && ctx.Err() == nil {
		// Checker diagnostics may contain URL credentials or response bodies. The
		// probe persists bounded availability text and a categorical reason in
		// fixed wording (domain.CheckFailure), never raw checker output.
		result.Message = m.Type + " check " + result.Status.String()
		if reason != "" {
			result.Message += ": " + reason
		}
		recordCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var observation domain.RegionalObservation
		observation, m, done.revision, err = s.record(recordCtx, config, assignment, result, at)
		cancel()
		if err == nil {
			interval = services.NextCheckDelay(m, observation.Status, result.RateLimit)
		}
	} else if ctx.Err() != nil {
		err = ctx.Err()
	}
	done.next, done.err = time.Now().UTC().Add(interval), err
	return done
}
