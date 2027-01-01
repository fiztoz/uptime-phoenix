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

// ShardedScheduler uses DB-leased sharding so multiple worker replicas
// can share the monitor load. Each worker claims a batch of monitors,
// runs checks only for its claimed set, and periodically refreshes leases.
//
// On shutdown it waits for its running checks and releases its leases so other
// workers can pick them up.
type ShardedScheduler struct {
	monitorRepo    ports.MonitorRepository
	leaseReader    ports.WorkerMonitorReader
	assignments    ports.MonitorProbeAssignmentRepository
	activation     ports.ProbeConfigActivationRepository
	fleet          ports.HubWorkerReadiness
	checkerFn      func(string) (ports.Checker, bool)
	heartbeatSvc   *services.HeartbeatService
	maintenanceSvc *services.MaintenanceService
	logger         *slog.Logger

	workerID  string
	batchSize int
	leaseTTL  time.Duration
	pollEvery time.Duration

	// fullPolls counts the polls since this worker has batchSize monitors or more.
	fullPolls int

	stopCh     chan struct{}
	lastCheck  sync.Map // monitorID int64 -> time.Time
	cadence    checkCadence
	pushArming pushArming
	slots      *checkSlots

	proxyResolver *proxyResolver
	outboundTrust services.OutboundTrustResolver
	access        *services.AccessService
}

// ShardedSchedulerConfig holds configuration for the sharded scheduler.
type ShardedSchedulerConfig struct {
	WorkerID  string        // unique identifier for this worker (e.g. hostname+pid)
	BatchSize int           // monitors per worker, exceeded only if no other worker has room (default 200)
	LeaseTTL  time.Duration // how long a lease lasts before expiry (default 5m)
	PollEvery time.Duration // how often to claim/refresh leases (default 30s)
}

// NewShardedScheduler creates a DB-leased sharded scheduler.
func NewShardedScheduler(
	monitorRepo ports.MonitorRepository,
	checkerFn func(string) (ports.Checker, bool),
	heartbeatSvc *services.HeartbeatService,
	maintenanceSvc *services.MaintenanceService,
	logger *slog.Logger,
	cfg ShardedSchedulerConfig,
) *ShardedScheduler {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 200
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = 5 * time.Minute
	}
	if cfg.PollEvery <= 0 {
		cfg.PollEvery = 30 * time.Second
	}

	leaseReader, _ := monitorRepo.(ports.WorkerMonitorReader)
	return &ShardedScheduler{
		monitorRepo:    monitorRepo,
		leaseReader:    leaseReader,
		checkerFn:      checkerFn,
		heartbeatSvc:   heartbeatSvc,
		maintenanceSvc: maintenanceSvc,
		logger:         logger,
		workerID:       cfg.WorkerID,
		batchSize:      cfg.BatchSize,
		leaseTTL:       cfg.LeaseTTL,
		pollEvery:      cfg.PollEvery,
		stopCh:         make(chan struct{}),
		proxyResolver:  newProxyResolver(nil),
		slots:          newCheckSlots(defaultCheckConcurrency),
	}
}

// SetProxyRepo attaches a proxy repository so monitors with ProxyID set
// route their checks through the configured proxy. Optional: when never
// called (or called with nil), proxy_id is ignored and checks run direct.
// Mirrors LocalScheduler.SetProxyRepo.
func (s *ShardedScheduler) SetProxyRepo(repo ports.ProxyRepository) {
	s.proxyResolver.setRepo(repo)
}

// SetOutboundTrustResolver decides each check's outbound reach from its
// monitor's owner. Mirrors LocalScheduler.SetOutboundTrustResolver.
func (s *ShardedScheduler) SetOutboundTrustResolver(r services.OutboundTrustResolver) {
	s.outboundTrust = r
}

// SetAccessService attaches the authorization choke point used immediately
// before privileged monitor execution. Mirrors LocalScheduler.SetAccessService.
func (s *ShardedScheduler) SetAccessService(access *services.AccessService) {
	s.access = access
}

// SetAssignmentRepo scopes hub execution to monitors the local probe may run.
func (s *ShardedScheduler) SetAssignmentRepo(repo ports.MonitorProbeAssignmentRepository) {
	s.assignments = repo
}

// SetActivationRepo attaches the active configuration store so scheduled checks
// capture and carry the active configuration revision.
func (s *ShardedScheduler) SetActivationRepo(repo ports.ProbeConfigActivationRepository) {
	s.activation = repo
}

// SetFleetReadiness attaches the attestation store this worker uses to declare
// that it enforces probe assignment ownership (verification matrix T34).
func (s *ShardedScheduler) SetFleetReadiness(repo ports.HubWorkerReadiness) {
	s.fleet = repo
}

// declareReadiness attests this worker's assignment protocol. It runs before any
// claim: a worker that leased monitors first would sit in the fleet roster as an
// unattested executor and block remote activation for the very fleet it belongs
// to. The attestation shares the lease TTL, so it expires on the same clock as
// the leases it vouches for and a departed worker cannot block activation
// forever. Failure is logged rather than fatal — staying unattested simply keeps
// remote activation refused, which is the safe direction.
func (s *ShardedScheduler) declareReadiness(ctx context.Context) {
	if s.fleet == nil {
		return
	}
	if err := s.fleet.DeclareWorker(ctx, s.workerID, ports.HubWorkerAssignmentProtocol, s.leaseTTL); err != nil {
		s.logger.Error("sharded scheduler: failed to declare assignment ownership",
			"worker_id", s.workerID, "error", err)
	}
}

// Run starts the sharded scheduler loop. Blocks until ctx is canceled, the running checks
// ended and the leases are released.
func (s *ShardedScheduler) Run(ctx context.Context) error {
	if s.leaseReader == nil || s.workerID == "" {
		return fmt.Errorf("sharded scheduler requires a worker ID and lease reader")
	}
	s.logger.Info("sharded scheduler starting", "worker_id", s.workerID)
	defer s.logger.Info("sharded scheduler stopped", "worker_id", s.workerID)

	// Release leases on shutdown, after the running checks: a result that is stored later
	// has no lease anymore and is refused.
	defer func() {
		if !s.slots.wait(checkStopTimeout) {
			s.logger.Warn("sharded scheduler: checks did not end in time")
		}
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if n, err := s.monitorRepo.ReleaseLeases(releaseCtx, s.workerID); err != nil {
			s.logger.Error("failed to release leases on shutdown", "error", err, "count", n)
		} else {
			s.logger.Info("released leases on shutdown", "count", n)
		}
	}()

	// Attest before the initial claim, then claim.
	s.declareReadiness(ctx)
	s.claim(ctx, 0)

	ticker := time.NewTicker(1 * time.Second)
	leaseTicker := time.NewTicker(s.pollEvery)
	defer ticker.Stop()
	defer leaseTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.stopCh:
			return nil
		case <-leaseTicker.C:
			// Periodically refresh leases and claim more monitors.
			s.refreshAndClaim(ctx)
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

// fullPollsBeforeExtra is how many polls a worker with batchSize monitors leaves free
// monitors to the other workers.
const fullPollsBeforeExtra = 3

// claim fetches a new batch of monitors from the DB. held is how many this worker has.
//
// ClaimBatch counts those too, so with batchSize as the limit a full worker gets nothing.
// Monitors that stay free, for example because another worker died, would never be checked
// if all workers are full. So a full worker takes more, but only now and then: a worker
// with room asks at every poll and usually gets them first.
func (s *ShardedScheduler) claim(ctx context.Context, held int) {
	limit := s.batchSize
	if held < s.batchSize {
		s.fullPolls = 0
	} else if s.fullPolls++; s.fullPolls >= fullPollsBeforeExtra {
		limit = held + s.batchSize
	}
	monitors, err := s.monitorRepo.ClaimBatch(ctx, s.workerID, limit, s.leaseTTL)
	if err != nil {
		s.logger.Error("sharded scheduler: failed to claim batch", "error", err)
		return
	}
	if limit > s.batchSize {
		if len(monitors) > held {
			s.logger.Warn("sharded scheduler: took monitors beyond the batch size because no other worker did",
				"worker_id", s.workerID, "count", len(monitors), "batch_size", s.batchSize)
		} else {
			s.fullPolls = 0 // Nothing was free.
		}
	}
	s.logger.Info("claimed monitors", "count", len(monitors), "worker_id", s.workerID)
}

// refreshAndClaim refreshes the lease on existing monitors and claims new ones.
func (s *ShardedScheduler) refreshAndClaim(ctx context.Context) {
	// Keep the attestation as fresh as the leases it vouches for.
	s.declareReadiness(ctx)

	// Refresh existing leases. TTL-aware and lock-safe: only leases still
	// inside their validity window extend. An expired lease is deliberately
	// left untouched so the ClaimBatch below reacquires it as a NEW lease
	// instance (epoch bump) — a refresh must never revive a lease in place, or
	// work queued under the pre-expiry instance would keep its authority.
	n, err := s.monitorRepo.RefreshLease(ctx, s.workerID, s.leaseTTL)
	if err != nil {
		s.logger.Error("sharded scheduler: failed to refresh lease", "error", err)
	} else if n > 0 {
		s.logger.Debug("refreshed leases", "count", n)
	}

	// Claim more monitors.
	s.claim(ctx, int(n))
}

// tick is called every second and runs checks for claimed monitors that are due.
func (s *ShardedScheduler) tick(ctx context.Context) {
	if s.leaseReader == nil || s.workerID == "" {
		return
	}
	// Re-read ownership on every tick: a previous claim is not evidence that
	// this worker still owns an unexpired lease after an outage or handoff.
	now := time.Now().UTC()
	monitors, err := s.leaseReader.ListByWorker(ctx, s.workerID, now.Add(-s.leaseTTL))
	if err != nil {
		s.logger.Error("sharded scheduler: failed to list leased monitors", "error", err)
		return
	}
	// Capture the lease fence NOW: this read is the queue-time evidence of
	// lease ownership. Recording re-validates it against the stored lease, so
	// a result from an expired or replaced lease instance cannot commit.
	fences := make(map[int64]*domain.LeaseFence, len(monitors))
	owned := make([]*domain.Monitor, 0, len(monitors))
	for _, leased := range monitors {
		fences[leased.Monitor.ID] = &domain.LeaseFence{
			WorkerID:   leased.WorkerID,
			LeaseEpoch: leased.LeaseEpoch,
			LeaseTTL:   s.leaseTTL,
		}
		owned = append(owned, leased.Monitor)
	}
	runnable, err := filterLocalRunnable(ctx, s.assignments, owned)
	if err != nil {
		s.logger.Error("sharded scheduler: failed to filter local assignments", "error", err)
		return
	}

	checks, err := captureScheduledChecks(ctx, runnable, s.activation, s.proxyResolver, s.outboundTrust)
	if err != nil {
		s.logger.Error("scheduler: capture applied settings failed", "error", err)
		return
	}
	s.pushArming.observe(checks, now)
	for _, check := range checks {
		if !s.shouldRun(check.Monitor, now) {
			continue
		}
		fence, ok := fences[check.Monitor.ID]
		if !ok {
			// Fail closed: a queued check without lease evidence would record
			// without authority.
			s.logger.Error("sharded scheduler: skipping check without lease fence",
				"monitor_id", check.Monitor.ID)
			continue
		}
		check.LeaseFence = fence
		s.lastCheck.Store(check.Monitor.ID, now)
		s.cadence.started(check.Monitor.ID)
		s.startCheck(ctx, check)
	}
}

func (s *ShardedScheduler) startCheck(ctx context.Context, check scheduledCheck) {
	s.slots.start(ctx, func() { s.runCheck(ctx, check) })
}

// shouldRun checks whether the monitor's interval, retry interval or
// rate-limit backoff has elapsed since the last check.
func (s *ShardedScheduler) shouldRun(m *domain.Monitor, now time.Time) bool {
	return s.cadence.due(m, &s.lastCheck, now)
}

// runCheck executes a single monitor check with panic recovery.
func (s *ShardedScheduler) runCheck(ctx context.Context, check scheduledCheck) {
	m := check.Monitor
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("sharded scheduler: panic in check goroutine",
				"monitor_id", m.ID,
				"monitor_type", m.Type,
				"panic", fmt.Sprintf("%v", r),
			)
		}
	}()

	allowed, err := monitorExecutionAllowed(ctx, s.monitorRepo, s.access, m)
	if err != nil {
		s.logger.Error("sharded scheduler: monitor execution authorization failed",
			"monitor_id", m.ID, "monitor_type", m.Type, "error", err)
		return
	}
	if !allowed {
		s.logger.Warn("sharded scheduler: skipping admin-only monitor owned by non-admin",
			"monitor_id", m.ID, "monitor_type", m.Type)
		return
	}

	// Check maintenance window.
	if s.maintenanceSvc != nil {
		if active, _ := s.maintenanceSvc.IsActive(ctx, m.ID); active {
			if err := s.heartbeatSvc.Record(heartbeatRecordContext(), m, ports.CheckResult{
				Status:               domain.StatusMaintenance,
				Message:              "maintenance window active",
				ConfigRevision:       check.ConfigRevision,
				AssignmentGeneration: check.Generation,
				LeaseFence:           check.LeaseFence,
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
		result.LeaseFence = check.LeaseFence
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

	checker, ok := s.checkerFn(m.Type)
	if !ok {
		s.logger.Warn("sharded scheduler: no checker for type",
			"monitor_id", m.ID, "type", m.Type,
		)
		return
	}

	// Perform the check using the captured execution settings.
	result, err := checker.Check(checkCtx, check.CheckConfig)
	if errors.Is(checkCtx.Err(), context.Canceled) {
		return // The scheduler stopped. That says nothing about the monitor.
	}
	if err != nil {
		result = ports.CheckResult{
			Status:  domain.StatusDown,
			Message: err.Error(),
		}
	}
	result.ConfigRevision = check.ConfigRevision
	result.AssignmentGeneration = check.Generation
	result.LeaseFence = check.LeaseFence

	// Apply upside-down mode.
	if m.UpsideDown {
		switch result.Status {
		case domain.StatusUp:
			result.Status = domain.StatusDown
		case domain.StatusDown:
			result.Status = domain.StatusUp
		}
	}

	status, recordErr := s.heartbeatSvc.RecordCheck(heartbeatRecordContext(), m, result)
	if s.cadence.settingsChanged(m.ID, &s.lastCheck, recordErr) {
		return
	}
	if recordErr != nil {
		s.logger.Error("sharded scheduler: failed to record heartbeat",
			"monitor_id", m.ID, "error", recordErr,
		)
		return
	}
	s.cadence.recorded(m.ID, status, result.RateLimit, time.Now().UTC())
}
