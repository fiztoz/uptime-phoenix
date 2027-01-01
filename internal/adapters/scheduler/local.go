// Package scheduler provides adapters for the ports.Scheduler interface.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// LocalScheduler runs monitor checks in-process using a ticker.
// Phase 1 default — zero external dependencies.
type LocalScheduler struct {
	monitorRepo    ports.MonitorRepository
	heartbeatRepo  ports.HeartbeatRepository
	assignments    ports.MonitorProbeAssignmentRepository
	activation     ports.ProbeConfigActivationRepository
	checkerFn      func(string) (ports.Checker, bool)
	heartbeatSvc   *services.HeartbeatService
	maintenanceSvc *services.MaintenanceService
	logger         *slog.Logger
	stopCh         chan struct{}
	lastCheck      sync.Map // monitorID int64 -> time.Time
	cadence        checkCadence
	pushArming     pushArming
	proxyResolver  *proxyResolver
	outboundTrust  services.OutboundTrustResolver
	access         *services.AccessService
	slots          *checkSlots
}

// NewLocalScheduler creates a new in-process scheduler.
func NewLocalScheduler(
	monitorRepo ports.MonitorRepository,
	heartbeatRepo ports.HeartbeatRepository,
	checkerFn func(string) (ports.Checker, bool),
	heartbeatSvc *services.HeartbeatService,
	maintenanceSvc *services.MaintenanceService,
	logger *slog.Logger,
) *LocalScheduler {
	return &LocalScheduler{
		monitorRepo:    monitorRepo,
		heartbeatRepo:  heartbeatRepo,
		checkerFn:      checkerFn,
		heartbeatSvc:   heartbeatSvc,
		maintenanceSvc: maintenanceSvc,
		logger:         logger,
		stopCh:         make(chan struct{}),
		proxyResolver:  newProxyResolver(nil),
		slots:          newCheckSlots(defaultCheckConcurrency),
	}
}

// SetProxyRepo attaches a proxy repository so monitors with ProxyID set
// route their checks through the configured proxy. Optional: when never
// called (or called with nil), proxy_id is ignored and checks run direct.
// Must be called before Run starts claiming/checking monitors to avoid a
// race on the first few ticks; run.go calls it immediately after construction.
func (s *LocalScheduler) SetProxyRepo(repo ports.ProxyRepository) {
	s.proxyResolver.setRepo(repo)
}

// SetOutboundTrustResolver decides each check's outbound reach from its
// monitor's owner (services.AccessService). Must be called before Run; when
// unset, every check gets the restricted tier.
func (s *LocalScheduler) SetOutboundTrustResolver(r services.OutboundTrustResolver) {
	s.outboundTrust = r
}

// SetAccessService attaches the authorization choke point used immediately
// before privileged monitor execution. Without it, database and Docker checks
// fail closed while ordinary monitor types keep their existing behavior.
func (s *LocalScheduler) SetAccessService(access *services.AccessService) {
	s.access = access
}

// SetAssignmentRepo scopes hub execution to monitors the local probe may run.
// Optional: when unset, every active monitor is eligible (tests and pre-035 data).
func (s *LocalScheduler) SetAssignmentRepo(repo ports.MonitorProbeAssignmentRepository) {
	s.assignments = repo
}

// SetActivationRepo attaches the active configuration store so scheduled checks
// capture and carry the active configuration revision.
func (s *LocalScheduler) SetActivationRepo(repo ports.ProbeConfigActivationRepository) {
	s.activation = repo
}

// Run starts the scheduler loop. Blocks until ctx is canceled and the running checks ended.
func (s *LocalScheduler) Run(ctx context.Context) error {
	s.logger.Info("scheduler starting")
	defer s.logger.Info("scheduler stopped")
	defer func() {
		if !s.slots.wait(checkStopTimeout) {
			s.logger.Warn("scheduler: checks did not end in time")
		}
	}()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.stopCh:
			return nil
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

type scheduledCheck struct {
	Monitor        *domain.Monitor
	Generation     int64
	ConfigRevision int64
	CheckConfig    map[string]any
	// OutboundTrust is the owner's outbound reach, attached to the check's
	// context for the network guard (see ownerTrust).
	OutboundTrust domain.OutboundTrust
	// LeaseFence pins the check to the worker lease instance that authorized
	// it (sharded scheduling only). Nil for ordinary local scheduling, which
	// runs without worker authority.
	LeaseFence *domain.LeaseFence
	// PushArmedAt is when this scheduler armed a push monitor's deadline
	// (see pushArming). Zero for other monitor types.
	PushArmedAt time.Time
}

// tick is called every second and runs checks for monitors that are due.
func (s *LocalScheduler) tick(ctx context.Context) {
	monitors, err := s.monitorRepo.ListActive(ctx)
	if err != nil {
		s.logger.Error("scheduler: failed to list active monitors", "error", err)
		return
	}
	runnable, err := filterLocalRunnable(ctx, s.assignments, monitors)
	if err != nil {
		s.logger.Error("scheduler: failed to filter local assignments", "error", err)
		return
	}

	checks, err := captureScheduledChecks(ctx, runnable, s.activation, s.proxyResolver, s.outboundTrust)
	if err != nil {
		s.logger.Error("scheduler: capture applied settings failed", "error", err)
		return
	}
	now := time.Now().UTC()
	s.pushArming.observe(checks, now)
	for _, check := range checks {
		if !s.shouldRun(check.Monitor, now) {
			continue
		}
		s.lastCheck.Store(check.Monitor.ID, now)
		s.cadence.started(check.Monitor.ID)
		s.startCheck(ctx, check)
	}
}

func (s *LocalScheduler) startCheck(ctx context.Context, check scheduledCheck) {
	s.slots.start(ctx, func() { s.runCheck(ctx, check) })
}

// checkConfigForMonitor builds the config map passed to checkers, merging
// per-monitor settings (e.g. accepted status codes) with type-specific config.
func checkConfigForMonitor(m *domain.Monitor) map[string]any {
	cfg := make(map[string]any, len(m.Config)+2)
	for k, v := range m.Config {
		cfg[k] = v
	}
	if len(m.AcceptedStatusCodes) > 0 {
		codes := make([]any, len(m.AcceptedStatusCodes))
		for i, c := range m.AcceptedStatusCodes {
			codes[i] = c
		}
		cfg["accepted_statuscodes"] = codes
	}
	if m.TLSIgnore {
		cfg["tls_ignore"] = true
	}
	if m.Timeout > 0 {
		cfg["timeout"] = m.Timeout
	}
	return cfg
}

// shouldRun checks whether the monitor's interval, retry interval or
// rate-limit backoff has elapsed since the last check.
func (s *LocalScheduler) shouldRun(m *domain.Monitor, now time.Time) bool {
	return s.cadence.due(m, &s.lastCheck, now)
}

// runCheck executes a single monitor check in a goroutine with panic recovery.
func (s *LocalScheduler) runCheck(ctx context.Context, check scheduledCheck) {
	m := check.Monitor
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("scheduler: panic in check goroutine",
				"monitor_id", m.ID,
				"monitor_type", m.Type,
				"panic", fmt.Sprintf("%v", r),
			)
		}
	}()

	allowed, err := monitorExecutionAllowed(ctx, s.monitorRepo, s.access, m)
	if err != nil {
		s.logger.Error("scheduler: monitor execution authorization failed",
			"monitor_id", m.ID, "monitor_type", m.Type, "error", err)
		return
	}
	if !allowed {
		s.logger.Warn("scheduler: skipping admin-only monitor owned by non-admin",
			"monitor_id", m.ID, "monitor_type", m.Type)
		return
	}

	// Check maintenance window first — if active, record MAINTENANCE status and skip real check.
	if s.maintenanceSvc != nil {
		if active, _ := s.maintenanceSvc.IsActive(ctx, m.ID); active {
			if err := s.heartbeatSvc.Record(heartbeatRecordContext(), m, ports.CheckResult{
				Status:               domain.StatusMaintenance,
				Message:              "maintenance window active",
				ConfigRevision:       check.ConfigRevision,
				AssignmentGeneration: check.Generation,
			}); err != nil && !s.cadence.settingsChanged(m.ID, &s.lastCheck, err) {
				s.logger.Warn("scheduler: record maintenance heartbeat failed", "monitor_id", m.ID, "error", err)
			}
			return
		}
	}

	// Push monitors are passive: pushes are recorded by the push endpoint,
	// and the scheduler only records a DOWN once a push is overdue (#161).
	if m.Type == "push" {
		result, record, err := s.heartbeatSvc.EvaluatePushDeadline(ctx, m, time.Now().UTC(), check.PushArmedAt)
		if err != nil {
			s.logger.Error("scheduler: push deadline failed", "monitor_id", m.ID, "error", err)
			return
		}
		if !record {
			return
		}
		result.ConfigRevision = check.ConfigRevision
		result.AssignmentGeneration = check.Generation
		if err := s.heartbeatSvc.Record(heartbeatRecordContext(), m, result); err != nil && !s.cadence.settingsChanged(m.ID, &s.lastCheck, err) {
			s.logger.Error("scheduler: failed to record push deadline heartbeat", "monitor_id", m.ID, "error", err)
		}
		return
	}

	// Create a timeout context for this check.
	timeout := time.Duration(m.Timeout * float64(time.Second))
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	checkCtx = domain.WithOutboundTrust(checkCtx, check.OutboundTrust)

	// Look up the checker for this monitor type.
	checker, ok := s.checkerFn(m.Type)
	if !ok {
		s.logger.Warn("scheduler: no checker registered for monitor type",
			"monitor_id", m.ID,
			"type", m.Type,
		)
		return
	}

	// Perform the check using the captured execution settings.
	result, err := checker.Check(checkCtx, check.CheckConfig)
	if errors.Is(checkCtx.Err(), context.Canceled) {
		return // The scheduler stopped. That says nothing about the monitor.
	}
	if err != nil {
		s.logger.Error("scheduler: check failed",
			"monitor_id", m.ID,
			"type", m.Type,
			"error", err,
		)
		// Check returned an error — treat as DOWN.
		result = ports.CheckResult{
			Status:  domain.StatusDown,
			Message: err.Error(),
		}
	}
	result.ConfigRevision = check.ConfigRevision
	result.AssignmentGeneration = check.Generation

	// Apply upside-down mode.
	if m.UpsideDown {
		switch result.Status {
		case domain.StatusUp:
			result.Status = domain.StatusDown
		case domain.StatusDown:
			result.Status = domain.StatusUp
		}
	}

	// Record the heartbeat on a fresh context — never reuse the check timeout context.
	status, recordErr := s.heartbeatSvc.RecordCheck(heartbeatRecordContext(), m, result)
	if s.cadence.settingsChanged(m.ID, &s.lastCheck, recordErr) {
		return
	}
	if recordErr != nil {
		s.logger.Error("scheduler: failed to record heartbeat",
			"monitor_id", m.ID,
			"error", recordErr,
		)
		return
	}
	s.cadence.recorded(m.ID, status, result.RateLimit, time.Now().UTC())
}

// monitorExecutionAllowed re-reads the current owner at the last shared
// boundary before a privileged checker is invoked. That prevents an applied
// configuration snapshot or queued check from preserving a former owner's
// administrator authority. Ordinary monitor types avoid the extra repository
// lookup and retain their existing scheduling path.
func monitorExecutionAllowed(ctx context.Context, monitors ports.MonitorRepository, access *services.AccessService, m *domain.Monitor) (bool, error) {
	if m == nil {
		return false, fmt.Errorf("monitor is nil")
	}
	if !services.IsAdminOnlyMonitorType(m.Type) {
		return true, nil
	}
	if monitors == nil || access == nil {
		return false, fmt.Errorf("privileged monitor authorization is unavailable")
	}
	current, err := monitors.GetByID(ctx, m.ID)
	if err != nil {
		return false, fmt.Errorf("load current monitor owner: %w", err)
	}
	if current == nil {
		return false, fmt.Errorf("load current monitor owner: %w", ports.ErrNotFound)
	}
	return access.CanUseMonitorType(ctx, current.UserID, m.Type)
}
