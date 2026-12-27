package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

const (
	conditionTransitionSamples = 2
	conditionHysteresisPoints  = 5.0
	// A database can answer with a long error. A probe refuses to store more than 4096
	// bytes, and an alert adds the monitor's name to the message.
	maxConditionMessage = 2048
)

type conditionNotifier interface {
	DispatchTracked(ctx context.Context, monitor *domain.Monitor, alert domain.AlertContext) (bool, error)
}

// MonitorConditionService persists typed auxiliary observations and emits
// warning/error/recovery notifications without changing heartbeat status.
type MonitorConditionService struct {
	repo        ports.MonitorConditionRepository
	notifier    conditionNotifier
	maintenance maintenanceChecker
	bus         ports.EventBus
	now         func() time.Time
	mu          sync.Mutex
	locks       map[string]*sync.Mutex
	unsent      map[string]*unsentCondition // by the key of locks
}

// unsentCondition is an alert that failed on every channel. It is only in memory: after a
// restart the next check tries again.
type unsentCondition struct {
	state    domain.ConditionState
	failures int64
	after    time.Time // when the next try is due
}

// NewMonitorConditionService creates the capacity-condition lifecycle service.
func NewMonitorConditionService(
	repo ports.MonitorConditionRepository,
	notifier conditionNotifier,
	maintenance maintenanceChecker,
	bus ports.EventBus,
) *MonitorConditionService {
	return &MonitorConditionService{
		repo:        repo,
		notifier:    notifier,
		maintenance: maintenance,
		bus:         bus,
		now:         time.Now,
		locks:       map[string]*sync.Mutex{},
		unsent:      map[string]*unsentCondition{},
	}
}

// OnCheck consumes typed observations from the owning heartbeat worker. All
// failures are logged and kept off the availability path.
func (s *MonitorConditionService) OnCheck(ctx context.Context, monitor *domain.Monitor, observations []domain.ConditionObservation) {
	if s == nil || s.repo == nil || monitor == nil || len(observations) == 0 {
		return
	}
	for i := range observations {
		if err := s.record(ctx, s.repo, monitor, observations[i], domain.LocalProbeID, 0); err != nil {
			slog.Error("monitor condition: record failed",
				"monitor_id", monitor.ID,
				"kind", observations[i].Kind,
				"error", err,
			)
		}
	}
}

// OnAssignmentCheck evaluates capacity state for a trusted owning assignment.
// It must never be used for hub replay of remote observations.
func (s *MonitorConditionService) OnAssignmentCheck(ctx context.Context, monitor *domain.Monitor, probeID string, generation int64, observations []domain.ConditionObservation) error {
	if s == nil || monitor == nil || monitor.ID <= 0 {
		return fmt.Errorf("missing condition evaluator or monitor: %w", domain.ErrValidation)
	}
	factory, ok := s.repo.(ports.RegionalConditionRepository)
	if !ok {
		return fmt.Errorf("condition repository does not support assignments: %w", domain.ErrValidation)
	}
	repo, err := factory.ForAssignment(probeID, generation)
	if err != nil {
		return err
	}
	for _, observation := range observations {
		if err := s.record(ctx, repo, monitor, observation, probeID, generation); err != nil {
			return err
		}
	}
	return nil
}

// ListAll returns all latest conditions. Authorization belongs to the caller.
func (s *MonitorConditionService) ListAll(ctx context.Context) ([]*domain.MonitorCondition, error) {
	return s.repo.ListAll(ctx)
}

// ListByMonitorIDs returns latest conditions for a scoped monitor set.
func (s *MonitorConditionService) ListByMonitorIDs(ctx context.Context, monitorIDs []int64) ([]*domain.MonitorCondition, error) {
	return s.repo.ListByMonitorIDs(ctx, monitorIDs)
}

func (s *MonitorConditionService) record(ctx context.Context, repo ports.MonitorConditionRepository, monitor *domain.Monitor, observation domain.ConditionObservation, probeID string, generation int64) error {
	if observation.Kind == "" {
		return fmt.Errorf("condition kind is required")
	}
	if !observation.State.IsValid() {
		return fmt.Errorf("invalid condition state %q", observation.State)
	}

	now := s.now().UTC()
	key := fmt.Sprintf("%d/%s/%d/%s", monitor.ID, probeID, generation, observation.Kind)
	unlock := s.lockKind(key)
	defer unlock()

	previous, err := repo.Get(ctx, monitor.ID, observation.Kind)
	if err != nil && !errors.Is(err, ports.ErrNotFound) && !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("load previous: %w", err)
	}
	if err != nil {
		previous = nil
	}
	promoted := PromoteCondition(previous, observation, monitor.ID, monitor.Interval, now)
	condition := &promoted
	condition.ProbeID, condition.AssignmentGeneration = probeID, generation
	if generation == 0 && previous != nil {
		condition.ProbeID, condition.AssignmentGeneration = previous.ProbeID, previous.AssignmentGeneration
	}

	if err := repo.Upsert(ctx, condition); err != nil {
		return fmt.Errorf("persist observation: %w", err)
	}
	if condition.State != "" {
		s.publish(ctx, condition)
	}

	if condition.ConsecutiveCount < conditionTransitionSamples {
		return nil
	}
	if !shouldNotifyCondition(condition) {
		s.tried(key, condition.State, false)
		return nil
	}
	if s.waiting(key, condition.State) {
		return nil
	}
	if s.maintenance != nil {
		active, maintenanceErr := s.maintenance.IsActive(ctx, monitor.ID)
		if maintenanceErr != nil {
			slog.Warn("monitor condition: maintenance check failed, continuing",
				"monitor_id", monitor.ID, "error", maintenanceErr)
		} else if active {
			return nil
		}
	}
	if s.notifier == nil {
		return nil
	}

	alert := conditionAlert(monitor, previous, condition, now)
	delivered, dispatchErr := s.notifier.DispatchTracked(ctx, monitor, alert)
	s.tried(key, condition.State, !delivered && dispatchErr != nil)
	if dispatchErr != nil {
		if !delivered {
			// A channel can deliver a message and still answer with an error. Remember
			// the try, so that a warning is followed by its recovery message.
			if condition.LastNotifiedState != domain.ConditionStateWarning && condition.LastNotifiedState != domain.ConditionStateError {
				condition.LastNotifiedState, condition.LastNotifiedAt = "", &now
				if err := repo.Upsert(ctx, condition); err != nil {
					return fmt.Errorf("persist notification try: %w", errors.Join(err, dispatchErr))
				}
			}
			return fmt.Errorf("dispatch: %w", dispatchErr)
		}
		slog.Warn("monitor condition: some notification channels failed",
			"monitor_id", monitor.ID, "kind", condition.Kind, "error", dispatchErr)
	}
	if !delivered {
		return nil
	}
	condition.LastNotifiedState = condition.State
	condition.LastNotifiedAt = &now
	if err := repo.Upsert(ctx, condition); err != nil {
		return fmt.Errorf("persist notification cursor: %w", err)
	}
	s.publish(ctx, condition)
	return nil
}

// PromoteCondition applies consecutive-sample promotion and warning hysteresis.
// It does not persist, notify, or consult maintenance.
func PromoteCondition(previous *domain.MonitorCondition, observation domain.ConditionObservation, monitorID int64, intervalSeconds int, now time.Time) domain.MonitorCondition {
	now = now.UTC()
	if observation.ObservedAt.IsZero() {
		observation.ObservedAt = now
	} else {
		observation.ObservedAt = observation.ObservedAt.UTC()
	}
	observation.StaleAfter = conditionStaleAfter(observation.ObservedAt, intervalSeconds)
	stable := conditionStableState(previous)
	applyConditionHysteresis(stable, &observation)
	candidate := observation.State
	condition := domain.MonitorCondition{
		MonitorID:            monitorID,
		ConditionObservation: observation,
		ConsecutiveState:     candidate,
		ConsecutiveCount:     1,
	}
	if candidate != domain.ConditionStateError {
		lastSuccess := observation.ObservedAt
		condition.LastSuccessAt = &lastSuccess
	}
	if previous != nil {
		condition.LastNotifiedState = previous.LastNotifiedState
		condition.LastNotifiedAt = previous.LastNotifiedAt
		if condition.LastSuccessAt == nil {
			condition.LastSuccessAt = previous.LastSuccessAt
		}
		if previous.ConsecutiveState == candidate {
			condition.ConsecutiveCount = previous.ConsecutiveCount + 1
		}
	}
	// A first successful sample with no confirmed state IS the baseline: it
	// confirms immediately. A first warning/error candidate stays unconfirmed
	// until its second consecutive sample, so no confident ok is fabricated for
	// a failed first sample.
	if conditionStableState(previous) == "" && candidate == domain.ConditionStateOK {
		condition.ConsecutiveCount = conditionTransitionSamples
	}
	if condition.ConsecutiveCount >= conditionTransitionSamples {
		condition.State = candidate
	} else {
		condition.State = stable
	}
	return condition
}

func conditionStableState(previous *domain.MonitorCondition) domain.ConditionState {
	if previous == nil {
		return ""
	}
	return previous.State
}

func applyConditionHysteresis(stable domain.ConditionState, observation *domain.ConditionObservation) {
	if observation == nil || stable != domain.ConditionStateWarning ||
		observation.State != domain.ConditionStateOK || observation.Percent == nil || observation.Threshold == nil {
		return
	}
	clearBelow := math.Max(0, *observation.Threshold-conditionHysteresisPoints)
	if *observation.Percent >= clearBelow {
		observation.State = domain.ConditionStateWarning
		observation.Message = fmt.Sprintf(
			"%s remains in warning until usage falls below %.1f%%",
			conditionLabel(observation.Resource, observation.Kind), clearBelow,
		)
	}
}

// waiting reports whether a failed alert has to wait before it is tried again.
func (s *MonitorConditionService) waiting(key string, state domain.ConditionState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	alert := s.unsent[key]
	return alert != nil && alert.state == state && s.now().Before(alert.after)
}

// tried stores the outcome of a try. Like a certificate alert, a failed one is tried again
// by the next check, then after growing waits.
func (s *MonitorConditionService) tried(key string, state domain.ConditionState, failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !failed {
		delete(s.unsent, key)
		return
	}
	alert := s.unsent[key]
	if alert == nil || alert.state != state {
		alert = &unsentCondition{state: state}
		s.unsent[key] = alert
	}
	alert.after = s.now()
	if alert.failures++; alert.failures > 1 {
		alert.after = alert.after.Add(CalculateBackoff(alert.failures - 1))
	}
}

// shouldNotifyCondition compares the state with the one that the channels were told last. A
// time without a state means that a warning or error was tried, but no channel confirmed it.
func shouldNotifyCondition(current *domain.MonitorCondition) bool {
	if current == nil || current.State == "" {
		return false
	}
	switch current.State {
	case domain.ConditionStateWarning, domain.ConditionStateError:
		return current.LastNotifiedState != current.State
	case domain.ConditionStateOK:
		return current.LastNotifiedState == domain.ConditionStateWarning || current.LastNotifiedState == domain.ConditionStateError ||
			(current.LastNotifiedState == "" && current.LastNotifiedAt != nil)
	default:
		return false
	}
}

func (s *MonitorConditionService) lockKind(key string) func() {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = map[string]*sync.Mutex{}
	}
	lk, ok := s.locks[key]
	if !ok {
		lk = &sync.Mutex{}
		s.locks[key] = lk
	}
	s.mu.Unlock()
	lk.Lock()
	return lk.Unlock
}

func conditionAlert(monitor *domain.Monitor, previous, current *domain.MonitorCondition, now time.Time) domain.AlertContext {
	previousState := domain.ConditionStateOK
	if previous != nil && previous.State != "" {
		previousState = previous.State
	}
	observedAt := current.ObservedAt.UTC()
	message := current.Message
	if current.State == domain.ConditionStateOK {
		message = fmt.Sprintf("%s recovered to normal", conditionLabel(current.Resource, current.Kind))
		if current.Percent != nil {
			message = fmt.Sprintf("%s recovered to %.1f%%", conditionLabel(current.Resource, current.Kind), *current.Percent)
		}
	}
	return domain.AlertContext{
		AlertScope:             domain.AlertScopeMonitor,
		DeliveryScope:          domain.IncidentScopeRegional,
		ProbeID:                current.ProbeID,
		AssignmentGeneration:   current.AssignmentGeneration,
		MonitorID:              monitor.ID,
		MonitorName:            monitor.Name,
		MonitorType:            monitor.Type,
		MonitorTarget:          monitor.Target(),
		MonitorDescription:     monitor.Description,
		MonitorOwner:           monitor.Owner,
		Status:                 domain.StatusUp,
		PreviousStatus:         domain.StatusUp,
		Message:                message,
		StartedAt:              now,
		EventKind:              domain.AlertEventCapacityCondition,
		ConditionKind:          current.Kind,
		ConditionState:         current.State,
		ConditionPreviousState: previousState,
		ConditionUsed:          current.Used,
		ConditionLimit:         current.Limit,
		ConditionPercent:       current.Percent,
		ConditionThreshold:     current.Threshold,
		ConditionUnit:          current.Unit,
		ConditionResource:      current.Resource,
		ConditionScope:         current.Scope,
		ConditionSource:        current.Source,
		ConditionObservedAt:    &observedAt,
	}
}

func conditionStaleAfter(observedAt time.Time, intervalSeconds int) time.Time {
	interval := time.Duration(intervalSeconds) * time.Second
	if interval < time.Minute {
		interval = time.Minute
	}
	return observedAt.Add(3 * interval)
}

func conditionLabel(resource, kind string) string {
	if resource != "" {
		return resource
	}
	if kind == domain.MonitorConditionSessionPool {
		return "Session pool"
	}
	return "Capacity"
}

func (s *MonitorConditionService) publish(ctx context.Context, condition *domain.MonitorCondition) {
	if s.bus != nil && domain.NormalizeProbeID(condition.ProbeID) == domain.LocalProbeID {
		_ = s.bus.Publish(ctx, ports.Event{Type: "condition.update", Payload: condition})
	}
}
