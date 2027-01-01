package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

const (
	deliveryClaimTimeout = 5 * time.Second
	// deliveryTurnTimeout is when the next alert stops waiting for one whose database
	// call hangs.
	deliveryTurnTimeout = 5 * time.Second
	// deliveryTimeout covers the checks before a send, the provider (10 seconds) and
	// storing the result. It ends 30 seconds before the lease, because the clock of
	// another hub process may be that far ahead.
	deliveryTimeout = 30 * time.Second
	// settingsTimeout is how long an alert waits for saved settings to be applied. That
	// takes a moment, or a few seconds if the hub has to try again. The provider still
	// has its full time afterwards.
	settingsTimeout = 15 * time.Second
)

// DeliveryConsumerConfig holds tunable parameters for outbox delivery processing.
type DeliveryConsumerConfig struct {
	LeaseDuration time.Duration // default 1m (bounded between 1s and 15m)
	MaxAttempts   int64         // default 5
	PublicURL     string        // optional, for AckURL
}

// DefaultDeliveryConsumerConfig returns safe default settings.
func DefaultDeliveryConsumerConfig() DeliveryConsumerConfig {
	return DeliveryConsumerConfig{
		LeaseDuration: time.Minute,
		MaxAttempts:   5,
	}
}

// ReconciliationAction represents the decision made immediately before provider I/O.
type ReconciliationAction int

const (
	ReconcileSendNormal ReconciliationAction = iota
	ReconcileSendDelayedSummary
	ReconcileSupersede
	ReconcileDropExpired
)

// ReconciliationDecision carries the action and an explanatory reason.
type ReconciliationDecision struct {
	Action ReconciliationAction
	Reason string
	Config *domain.LocalProbeConfigDefinition // Captured settings matching the applied hash.
}

// DeliveryOutboxConsumer processes due delivery intents from the regional outbox.
// It executes pre-send reconciliation immediately before calling provider I/O.
type DeliveryOutboxConsumer struct {
	outbox        ports.LocalDeliveryQueue
	assignments   ports.MonitorProbeAssignmentRepository
	activations   ports.ProbeConfigActivationRepository
	incidents     ports.ProbeIncidentRepository
	notifs        ports.NotificationRepository
	monitorNotifs ports.MonitorNotificationRepository
	monitors      ports.MonitorRepository
	alerts        ports.AlertRepository
	templates     ports.NotificationTemplateRepository
	maintenance   maintenanceChecker
	cronEval      ports.CronEvaluator
	senders       map[string]ports.NotificationSender
	tagReader     NotificationTagReader
	authorizer    ports.LocalDeliveryAuthorizer
	journal       ports.SourceProviderAttemptJournal
	cfg           DeliveryConsumerConfig
	now           func() time.Time
	outboundTrust OutboundTrustResolver // optional: unset means restricted
	unapplied     atomic.Bool           // an alert waited in vain for saved settings
	turn          chan struct{}         // see takeTurn
}

// SetOutboundTrustResolver decides each delivery's outbound reach from the
// notification's owner. Mirrors NotificationService.SetOutboundTrustResolver.
func (c *DeliveryOutboxConsumer) SetOutboundTrustResolver(r OutboundTrustResolver) {
	c.outboundTrust = r
}

// NewDeliveryOutboxConsumer creates a new outbox delivery consumer.
func NewDeliveryOutboxConsumer(
	outbox ports.LocalDeliveryQueue,
	notifs ports.NotificationRepository,
	cfg DeliveryConsumerConfig,
) *DeliveryOutboxConsumer {
	if cfg.LeaseDuration < time.Second || cfg.LeaseDuration > 15*time.Minute {
		cfg.LeaseDuration = time.Minute
	}
	if cfg.MaxAttempts < 1 {
		cfg.MaxAttempts = 5
	}
	return &DeliveryOutboxConsumer{
		outbox:  outbox,
		notifs:  notifs,
		senders: make(map[string]ports.NotificationSender),
		cfg:     cfg,
		now:     time.Now,
		turn:    make(chan struct{}, 1),
	}
}

// SetAssignmentRepository attaches assignment tracking for generation fences.
func (c *DeliveryOutboxConsumer) SetAssignmentRepository(repo ports.MonitorProbeAssignmentRepository) {
	c.assignments = repo
}

// SetProviderAuthority attaches final stored-work authorization and completion.
// Configure both before starting the protected local consumer.
func (c *DeliveryOutboxConsumer) SetProviderAuthority(authorizer ports.LocalDeliveryAuthorizer, journal ports.SourceProviderAttemptJournal) {
	c.authorizer, c.journal = authorizer, journal
}

// SetActivationRepository attaches active configuration revision tracking.
func (c *DeliveryOutboxConsumer) SetActivationRepository(repo ports.ProbeConfigActivationRepository) {
	c.activations = repo
}

// SetIncidentRepository attaches incident lifecycle tracking.
func (c *DeliveryOutboxConsumer) SetIncidentRepository(repo ports.ProbeIncidentRepository) {
	c.incidents = repo
}

// SetMonitorNotificationRepository attaches monitor-channel link verification.
func (c *DeliveryOutboxConsumer) SetMonitorNotificationRepository(repo ports.MonitorNotificationRepository) {
	c.monitorNotifs = repo
}

// SetMonitorRepository attaches monitor metadata lookup.
func (c *DeliveryOutboxConsumer) SetMonitorRepository(repo ports.MonitorRepository) {
	c.monitors = repo
}

// SetAlertRepository attaches alert entity lookup (for ack tokens).
func (c *DeliveryOutboxConsumer) SetAlertRepository(repo ports.AlertRepository) {
	c.alerts = repo
}

// SetTemplateRepository attaches reusable notification templates.
func (c *DeliveryOutboxConsumer) SetTemplateRepository(repo ports.NotificationTemplateRepository) {
	c.templates = repo
}

// SetMaintenanceChecker attaches active maintenance window suppression.
func (c *DeliveryOutboxConsumer) SetMaintenanceChecker(m maintenanceChecker) {
	c.maintenance = m
}

// SetCronEvaluator attaches cron expression evaluator for maintenance schedules.
func (c *DeliveryOutboxConsumer) SetCronEvaluator(eval ports.CronEvaluator) {
	c.cronEval = eval
}

// SetTagReader attaches monitor tag metadata.
func (c *DeliveryOutboxConsumer) SetTagReader(reader NotificationTagReader) {
	c.tagReader = reader
}

// RegisterSender registers a notification sender for a specific provider type.
func (c *DeliveryOutboxConsumer) RegisterSender(sender ports.NotificationSender) {
	c.senders[sender.Type()] = sender
}

// ProcessBatch handles every due delivery of probeID and returns their count. Each
// channel gets one alert at a time, in order, and no channel waits for another, so
// one that hangs delays only its own alerts. An alert is claimed right before it is
// sent: its lease never runs while it waits for the alerts before it. As long as
// something is being sent, each tick looks for new work. A nil tick is allowed.
// Several hub processes don't wait for each other, so together they can send a
// channel several alerts at the same time.
//
// Only every tick looks for the start of the due alerts, because that has to pass all
// alerts ever sent. It counts those of busy channels too. Otherwise an older alert of a
// channel that is always busy, for example after its lease ended, would have to wait
// for all newer ones.
func (c *DeliveryOutboxConsumer) ProcessBatch(ctx context.Context, probeID string, tick <-chan time.Time) (int, error) {
	processed := 0
	busy := map[int64]bool{}
	finished := make(chan int64)
	var since time.Time // where claims start; zero if that is not known yet
	for {
		delivery, err := c.claimNext(ctx, probeID, &since, slices.Collect(maps.Keys(busy)))
		if delivery != nil {
			processed++
			busy[delivery.NotificationID] = true
			go func() {
				defer func() { finished <- delivery.NotificationID }()
				ctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
				defer cancel()
				if err := c.deliver(ctx, *delivery); err != nil {
					slog.Error("delivery consumer process error",
						"delivery_id", delivery.DeliveryID,
						"monitor_id", delivery.MonitorID,
						"error", err)
				}
			}()
			continue
		}
		if len(busy) == 0 {
			return processed, err
		}
		if err != nil && ctx.Err() == nil {
			slog.Error("delivery consumer claim failed while sending", "error", err)
		}
		select {
		case channel := <-finished:
			delete(busy, channel)
		case <-tick:
			since = time.Time{}
		}
	}
}

// claimNext claims the longest due alert that is not for a busy channel. It returns nil
// if there is none.
func (c *DeliveryOutboxConsumer) claimNext(ctx context.Context, probeID string, since *time.Time, busy []int64) (*domain.QueuedDelivery, error) {
	done, err := c.takeTurn(ctx)
	if err != nil {
		return nil, fmt.Errorf("delivery consumer claim: %w", err)
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, deliveryClaimTimeout)
	defer cancel()
	if c.unapplied.Load() {
		if settings, ok := c.activations.(ports.LocalAppliedConfigReader); ok {
			if _, err := settings.ReadAppliedLocal(ctx); errors.Is(err, ports.ErrSettingsNotApplied) {
				return nil, nil
			}
		}
		c.unapplied.Store(false)
	}
	now := c.now().UTC()
	if since.IsZero() {
		oldest, err := c.outbox.OldestDueDelivery(ctx, probeID, now)
		if err != nil {
			return nil, fmt.Errorf("delivery consumer look: %w", err)
		}
		if oldest.IsZero() {
			*since = now // New alerts are due from now on.
			return nil, nil
		}
		*since = oldest
	}
	delivery, err := c.outbox.ClaimNextDelivery(ctx, probeID, now, *since, c.cfg.LeaseDuration, busy)
	if err != nil {
		return nil, fmt.Errorf("delivery consumer claim: %w", err)
	}
	return delivery, nil
}

// takeTurn waits until no other alert is being claimed or checked. The checks before a
// send lock all settings. On MariaDB a save that adds a row, such as a channel to a
// monitor, only gets in while nobody holds such a lock. Checks that overlap would keep it
// waiting until the last alert of a burst is sent. Claims take turns too, so that an alert
// doesn't use up its lease in a queue.
func (c *DeliveryOutboxConsumer) takeTurn(ctx context.Context) (done func(), err error) {
	select {
	case c.turn <- struct{}{}:
		release := sync.OnceFunc(func() { <-c.turn })
		expiry := time.AfterFunc(deliveryTurnTimeout, release)
		return func() { expiry.Stop(); release() }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// deliver tries again while saved settings are not applied yet. Until then the checks
// before a send refuse every alert, and it would wait for the end of its lease. If that
// takes too long, no other alert is claimed before they are applied: every claim counts
// as a try, and an alert has only a few.
func (c *DeliveryOutboxConsumer) deliver(ctx context.Context, delivery domain.QueuedDelivery) error {
	for deadline := time.Now().Add(settingsTimeout); ; {
		err := c.ProcessOne(ctx, delivery)
		if !errors.Is(err, ports.ErrSettingsNotApplied) {
			return err
		}
		if !time.Now().Before(deadline) {
			c.unapplied.Store(true)
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

// ProcessOne performs pre-send reconciliation, executes provider I/O if valid,
// and atomically records the final outcome via FinishDelivery.
func (c *DeliveryOutboxConsumer) ProcessOne(ctx context.Context, delivery domain.QueuedDelivery) error {
	checked, err := c.takeTurn(ctx)
	if err != nil {
		return err
	}
	defer checked()
	now := c.now().UTC()
	claim := domain.DeliveryClaim{
		DeliveryID: delivery.DeliveryID,
		ProbeID:    delivery.ProbeID,
		Attempt:    delivery.Attempt,
		LeaseToken: delivery.LeaseToken,
	}

	decision, notif, monitor, err := c.ReconcileBeforeSend(ctx, delivery)
	if err != nil {
		return fmt.Errorf("reconciliation error: %w", err)
	}

	switch decision.Action {
	case ReconcileDropExpired:
		// Lease expired before we could process. Discard without side effects.
		slog.Warn("delivery consumer: lease expired, dropping attempt",
			"delivery_id", delivery.DeliveryID,
			"attempt", delivery.Attempt)
		return nil

	case ReconcileSupersede:
		// Invariant failed (stale generation, removed channel, maintenance, acked resend).
		slog.Info("delivery consumer: superseding delivery",
			"delivery_id", delivery.DeliveryID,
			"reason", decision.Reason)
		result := domain.DeliveryResult{
			Status: domain.DeliveryStatusSuperseded,
			At:     now,
		}
		if finishErr := c.outbox.FinishDelivery(ctx, claim, result); finishErr != nil {
			if errors.Is(finishErr, ports.ErrConflict) {
				return nil
			}
			return fmt.Errorf("finish superseded delivery: %w", finishErr)
		}
		return nil

	case ReconcileSendDelayedSummary:
		// Recovery committed its own durable summary intent. Finish only this
		// obsolete DOWN; never perform an untracked provider send here.
		return c.outbox.FinishDelivery(ctx, claim, domain.DeliveryResult{Status: domain.DeliveryStatusSuperseded, At: c.now().UTC()})

	case ReconcileSendNormal:
		// Proceed to provider I/O.
		return c.executeSendAndFinish(ctx, claim, delivery, notif, monitor, decision.Config, checked)
	}

	return nil
}

// ReconcileBeforeSend verifies all pre-send invariants immediately before provider I/O.
func (c *DeliveryOutboxConsumer) ReconcileBeforeSend(
	ctx context.Context,
	delivery domain.QueuedDelivery,
) (ReconciliationDecision, *domain.Notification, *domain.Monitor, error) {
	now := c.now().UTC()

	// 1. Check claim authority & lease expiry.
	stored, err := c.outbox.GetDeliveryIntent(ctx, delivery.ProbeID, delivery.DeliveryID)
	if err != nil {
		return ReconciliationDecision{}, nil, nil, err
	}
	if stored.Status != domain.DeliveryStatusLeased || stored.Attempt != delivery.Attempt || stored.LeaseToken != delivery.LeaseToken {
		return ReconciliationDecision{Action: ReconcileDropExpired, Reason: "claim_superseded"}, nil, nil, nil
	}
	if stored.LeaseUntil == nil || !now.Before(stored.LeaseUntil.UTC()) {
		return ReconciliationDecision{Action: ReconcileDropExpired, Reason: "lease_expired"}, nil, nil, nil
	}

	// 2. Check assignment generation and active state.
	if c.assignments != nil {
		set, err := c.assignments.GetByMonitorID(ctx, delivery.MonitorID)
		if errors.Is(err, ports.ErrNotFound) {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "assignment_superseded"}, nil, nil, nil
		} else if err != nil {
			return ReconciliationDecision{}, nil, nil, err
		}
		if set == nil {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "assignment_superseded"}, nil, nil, nil
		}
		found := false
		for _, a := range set.Assignments {
			if a.ProbeID == delivery.ProbeID && a.Generation == delivery.AssignmentGeneration {
				found = true
				break
			}
		}
		if !found {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "assignment_superseded"}, nil, nil, nil
		}
	}

	// 3. Check active configuration & channel version.
	var applied *domain.LocalProbeConfigDefinition
	if c.activations != nil {
		active, err := c.activations.GetActive(ctx, delivery.ProbeID)
		if errors.Is(err, ports.ErrNotFound) {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "channel_version_rotated"}, nil, nil, nil
		} else if err != nil {
			return ReconciliationDecision{}, nil, nil, err
		}
		if active == nil {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "channel_version_rotated"}, nil, nil, nil
		}
		if reader, ok := c.activations.(ports.LocalDeliveryConfigReader); ok {
			applied, err = reader.ReadAppliedLocalDelivery(ctx, delivery.NotificationID, delivery.NotificationVersion)
		} else {
			// Older adapters cannot authenticate an earlier channel. Fail closed.
			if active.Revision != delivery.NotificationVersion {
				return ReconciliationDecision{Action: ReconcileSupersede, Reason: "channel_version_rotated"}, nil, nil, nil
			}
			reader, ok := c.activations.(ports.LocalAppliedConfigReader)
			if !ok {
				return ReconciliationDecision{}, nil, nil, domain.ErrValidation
			}
			applied, err = reader.ReadAppliedLocal(ctx)
		}
		if err != nil {
			// Source edits may precede refresh. Never turn that transient conflict
			// into a permanent lost alert; the claim can be retried after activation.
			return ReconciliationDecision{}, nil, nil, err
		}
		if applied == nil {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "channel_version_rotated"}, nil, nil, nil
		}
	}

	// 4. Check notification channel existence and active state.
	var notif *domain.Notification
	if applied != nil {
		for _, channel := range applied.Notifications {
			if channel.ID == delivery.NotificationID {
				notif = channel
				break
			}
		}
		if notif == nil || !notif.Active {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "channel_disabled"}, nil, nil, nil
		}
	} else if c.notifs != nil {
		var err error
		notif, err = c.notifs.GetByID(ctx, delivery.NotificationID)
		if errors.Is(err, ports.ErrNotFound) {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "channel_removed"}, nil, nil, nil
		} else if err != nil {
			return ReconciliationDecision{}, nil, nil, err
		}
		if notif == nil {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "channel_removed"}, nil, nil, nil
		}
		if !notif.Active {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "channel_disabled"}, notif, nil, nil
		}
	}

	// 5. Check monitor-channel link.
	if applied != nil {
		linked := false
		for _, a := range applied.Assignments {
			if a.Monitor != nil && a.Monitor.ID == delivery.MonitorID {
				// Direct links
				for _, link := range a.NotificationLinks {
					if delivery.EscalationStep == 0 && link.NotificationID == delivery.NotificationID {
						linked = true
						break
					}
				}
				if linked {
					break
				}
				// Escalation policy channels
				if delivery.EscalationStep > 0 && a.EscalationPolicyID != nil && *a.EscalationPolicyID == delivery.EscalationPolicyID {
					for _, policy := range applied.Policies {
						if policy != nil && policy.ID == *a.EscalationPolicyID && policy.Enabled {
							for _, step := range policy.Steps {
								if step.StepOrder != delivery.EscalationStep {
									continue
								}
								for _, notifID := range step.NotificationIDs {
									if notifID == delivery.NotificationID {
										linked = true
										break
									}
								}
								if linked {
									break
								}
							}
						}
						if linked {
							break
						}
					}
				}
				if linked {
					break
				}
			}
		}
		if !linked {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "channel_unlinked"}, notif, nil, nil
		}
	} else if c.monitorNotifs != nil {
		links, err := c.monitorNotifs.ListByMonitor(ctx, delivery.MonitorID)
		if err != nil {
			return ReconciliationDecision{}, nil, nil, fmt.Errorf("check monitor links: %w", err)
		}
		linked := false
		for _, link := range links {
			if delivery.EscalationStep == 0 && link.NotificationID == delivery.NotificationID {
				linked = true
				break
			}
		}
		if !linked {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "channel_unlinked"}, notif, nil, nil
		}
	}

	// 6. Check maintenance window.
	if applied != nil {
		inMaintenance := false
		now := c.now().UTC()
		for _, m := range applied.Maintenance {
			if m.Window == nil || !m.Window.Active {
				continue
			}
			covers := false
			for _, mid := range m.MonitorIDs {
				if mid == delivery.MonitorID {
					covers = true
					break
				}
			}
			if !covers {
				continue
			}
			if m.Window.Strategy == "single" {
				if !now.Before(m.Window.StartDate.UTC()) && now.Before(m.Window.EndDate.UTC()) {
					inMaintenance = true
					break
				}
			} else if m.Window.Strategy == "cron" && m.Window.CronExpr != "" && c.cronEval != nil {
				loc := locationForTimezone(m.Window.Timezone)
				if c.cronEval.IsWindowActive(m.Window.CronExpr, m.Window.Duration, now, loc) {
					inMaintenance = true
					break
				}
			}
		}
		if inMaintenance {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "maintenance_active"}, notif, nil, nil
		}
	} else if c.maintenance != nil {
		inMaintenance, err := c.maintenance.IsActive(ctx, delivery.MonitorID)
		if err != nil {
			return ReconciliationDecision{}, nil, nil, err
		}
		if inMaintenance {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "maintenance_active"}, notif, nil, nil
		}
	}

	// 7. Check incident lifecycle & acknowledgement.
	var monitor *domain.Monitor
	if applied != nil {
		for _, a := range applied.Assignments {
			if a.Monitor.ID == delivery.MonitorID && a.Generation == delivery.AssignmentGeneration {
				if !a.Monitor.Active {
					return ReconciliationDecision{Action: ReconcileSupersede, Reason: "monitor_disabled"}, notif, nil, nil
				}
				monitor = a.Monitor
				break
			}
		}
		if monitor == nil {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "assignment_superseded"}, nil, nil, nil
		}
	} else if c.monitors != nil {
		monitor, err = c.monitors.GetByID(ctx, delivery.MonitorID)
		if err != nil {
			return ReconciliationDecision{}, nil, nil, err
		}
	}

	if c.incidents != nil {
		incident, err := c.incidents.GetIncident(ctx, delivery.SourceAlertID)
		if err != nil {
			return ReconciliationDecision{}, nil, nil, err
		}
		if incident != nil {
			// Recovery already queued a durable summary when needed; retire the old DOWN.
			if delivery.CheckStatus == domain.StatusDown &&
				(incident.Status == domain.AlertStatusResolved || incident.ResolvedAt != nil) {
				return ReconciliationDecision{Action: ReconcileSendDelayedSummary, Reason: "recovered_delayed_summary"}, notif, monitor, nil
			}
			// Acknowledgement suppresses DOWN, including the first claimed attempt.
			if incident.AckedAt != nil && delivery.CheckStatus == domain.StatusDown {
				if delivery.EventKind == domain.DeliveryEventIncidentSummary {
					// Summaries can still be sent.
				} else {
					// Recovery work remains eligible.
					return ReconciliationDecision{Action: ReconcileSupersede, Reason: "acknowledged_resend"}, notif, monitor, nil
				}
			}
		}
	}

	// A message that the monitor is up is wrong once it is down again. A summary says when
	// it was down, and it is the only notice of that outage.
	if c.alerts != nil && delivery.CheckStatus == domain.StatusUp && delivery.EventKind == domain.DeliveryEventStatusChange {
		open, err := c.alerts.GetOpenByMonitorID(ctx, delivery.MonitorID)
		if err != nil && !errors.Is(err, ports.ErrNotFound) {
			return ReconciliationDecision{}, nil, nil, err
		}
		if err == nil && open != nil && open.SourceAlertID != delivery.SourceAlertID {
			return ReconciliationDecision{Action: ReconcileSupersede, Reason: "monitor_down_again"}, notif, monitor, nil
		}
	}

	return ReconciliationDecision{Action: ReconcileSendNormal, Reason: "valid", Config: applied}, notif, monitor, nil
}

func (c *DeliveryOutboxConsumer) executeSendAndFinish(
	ctx context.Context,
	claim domain.DeliveryClaim,
	delivery domain.QueuedDelivery,
	notif *domain.Notification,
	monitor *domain.Monitor,
	applied *domain.LocalProbeConfigDefinition,
	checked func(),
) error {
	now := c.now().UTC()

	if notif == nil {
		result := domain.DeliveryResult{
			Status:    domain.DeliveryStatusFailed,
			ErrorCode: domain.ErrCodeUnknownSenderType,
			At:        now,
		}
		return c.outbox.FinishDelivery(ctx, claim, result)
	}

	sender, ok := c.senders[notif.Type]
	if !ok {
		result := domain.DeliveryResult{
			Status:    domain.DeliveryStatusFailed,
			ErrorCode: domain.ErrCodeUnknownSenderType,
			At:        now,
		}
		return c.outbox.FinishDelivery(ctx, claim, result)
	}

	ackURL := c.resolveAckURL(ctx, delivery, notif)
	alertContext := c.buildAlertContext(ctx, delivery, notif, monitor, ackURL, delivery.EventKind, applied)

	// NOTE on crash window:
	// If the provider accepts the send below, but the probe process crashes
	// before FinishDelivery commits, the delivery intent remains leased until
	// lease_until expires. Upon expiry, a subsequent claim may retry the send,
	// leading to an external duplicate. This window is unavoidable in distributed
	// systems without provider-side idempotency keys.
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var providerAttemptID string
	if c.authorizer != nil {
		if c.activations == nil || c.journal == nil {
			return domain.ErrInternal
		}
		active, err := c.activations.GetActive(sendCtx, domain.LocalProbeID)
		if err != nil {
			return err
		}
		if active == nil || applied == nil || active.Revision != applied.Revision {
			return ports.ErrSettingsNotApplied
		}
		grant, err := c.authorizer.AuthorizeLocalDelivery(sendCtx, claim, *active, 10*time.Second)
		if err != nil {
			return err
		}
		if grant == nil || grant.Config == nil || grant.AttemptID == "" {
			return domain.ErrInternal
		}
		providerAttemptID = grant.AttemptID
		// Provider work and rendering use only the exact authenticated grant,
		// not an earlier observational read or caller-supplied queue fields.
		delivery, applied = grant.Delivery, grant.Config
		notif, monitor = nil, nil
		for _, channel := range applied.Notifications {
			if channel != nil && channel.ID == delivery.NotificationID {
				notif = channel
				break
			}
		}
		for _, assignment := range applied.Assignments {
			if assignment.Monitor != nil && assignment.Monitor.ID == delivery.MonitorID {
				monitor = assignment.Monitor
				break
			}
		}
		if notif == nil || monitor == nil || !notif.Active {
			if err := finishProviderAttemptState(ctx, c.journal, providerAttemptID, domain.ProviderAttemptNotStarted); err != nil {
				return err
			}
			return domain.ErrInternal
		}
		sender, ok = c.senders[notif.Type]
		if !ok {
			if err := finishProviderAttemptState(ctx, c.journal, providerAttemptID, domain.ProviderAttemptNotStarted); err != nil {
				return err
			}
			return c.outbox.FinishDelivery(ctx, claim, domain.DeliveryResult{Status: domain.DeliveryStatusFailed, At: c.now().UTC(), ErrorCode: domain.ErrCodeUnknownSenderType})
		}
		ackURL = c.resolveAckURL(sendCtx, delivery, notif)
		alertContext = c.buildAlertContext(sendCtx, delivery, notif, monitor, ackURL, delivery.EventKind, applied)
		if err := sendCtx.Err(); err != nil {
			if finishErr := finishProviderAttemptState(ctx, c.journal, providerAttemptID, domain.ProviderAttemptNotStarted); finishErr != nil {
				return finishErr
			}
			return err
		}
	}
	checked() // The next alert doesn't wait for the provider.
	sendErr := sender.Send(notificationSendContext(sendCtx, c.outboundTrust, notif), notif.Config, alertContext)
	cancel()
	if err := finishProviderAttempt(ctx, c.journal, providerAttemptID, sendErr); err != nil {
		return err
	}
	now = c.now().UTC()

	var result domain.DeliveryResult
	if sendErr == nil {
		result = domain.DeliveryResult{
			Status: domain.DeliveryStatusSent,
			At:     now,
		}
	} else {
		code, transient := ClassifyDeliveryError(sendErr)
		if transient && delivery.Attempt < c.cfg.MaxAttempts {
			retryAt := now.Add(CalculateBackoff(delivery.Attempt))
			result = domain.DeliveryResult{
				Status:    domain.DeliveryStatusRetrying,
				ErrorCode: code,
				At:        now,
				RetryAt:   retryAt,
			}
		} else {
			result = domain.DeliveryResult{
				Status:    domain.DeliveryStatusFailed,
				ErrorCode: code,
				At:        now,
			}
		}
	}

	if err := c.outbox.FinishDelivery(ctx, claim, result); err != nil {
		if errors.Is(err, ports.ErrConflict) {
			slog.Warn("delivery consumer: finish delivery conflict (stale attempt)",
				"delivery_id", delivery.DeliveryID,
				"attempt", delivery.Attempt)
			return nil
		}
		return fmt.Errorf("finish delivery outcome: %w", err)
	}
	if sendErr == nil {
		c.markInitialNotified(ctx, delivery, now)
	}

	return nil
}

// markInitialNotified records on the alert that the outage was announced. The queue does not
// need this, but a hub that is set up without remote probes later sends its alerts during
// the checks, and it would announce every open outage without this mark again.
func (c *DeliveryOutboxConsumer) markInitialNotified(ctx context.Context, delivery domain.QueuedDelivery, at time.Time) {
	recorder, ok := c.alerts.(ports.AlertInitialNotificationRecorder)
	if !ok || delivery.ProbeID != domain.LocalProbeID || delivery.EventKind != domain.DeliveryEventStatusChange ||
		delivery.CheckStatus != domain.StatusDown || delivery.EscalationStep != 0 {
		return
	}
	open, err := c.alerts.GetOpenByMonitorID(ctx, delivery.MonitorID)
	if errors.Is(err, ports.ErrNotFound) {
		return
	}
	if err == nil && open.SourceAlertID == delivery.SourceAlertID && open.InitialNotifiedAt == nil {
		err = recorder.MarkInitialNotified(ctx, open.ID, at)
	}
	if err != nil {
		slog.Warn("delivery consumer: mark initial notified failed",
			"monitor_id", delivery.MonitorID, "delivery_id", delivery.DeliveryID, "error", err)
	}
}

func (c *DeliveryOutboxConsumer) buildAlertContext(
	ctx context.Context,
	delivery domain.QueuedDelivery,
	notif *domain.Notification,
	monitor *domain.Monitor,
	ackURL string,
	eventKind string,
	applied *domain.LocalProbeConfigDefinition,
) domain.AlertContext {
	startedAt := delivery.StartedAt.UTC()
	var duration time.Duration
	if delivery.ResolvedAt != nil {
		duration = delivery.ResolvedAt.UTC().Sub(startedAt)
		if duration < 0 {
			duration = 0
		}
	} else if !startedAt.IsZero() {
		duration = c.now().UTC().Sub(startedAt)
		if duration < 0 {
			duration = 0
		}
	}

	monitorName := fmt.Sprintf("Monitor %d", delivery.MonitorID)
	monitorType := ""
	monitorTarget := ""
	monitorDesc := ""
	monitorOwner := ""
	if monitor != nil {
		monitorName = monitor.Name
		monitorType = monitor.Type
		monitorTarget = monitor.Target()
		monitorDesc = monitor.Description
		monitorOwner = monitor.Owner
	}

	msg := delivery.CheckOutput
	if eventKind == domain.DeliveryEventIncidentSummary {
		resolvedStr := "unknown"
		if delivery.ResolvedAt != nil {
			resolvedStr = delivery.ResolvedAt.UTC().Format(time.RFC3339)
		}
		msg = fmt.Sprintf("%s was DOWN from %s to %s (recovered)",
			monitorName, startedAt.Format(time.RFC3339), resolvedStr)
	} else if msg == "" {
		msg = fmt.Sprintf("%s is %s", monitorName, delivery.CheckStatus.String())
	}

	if delivery.EscalationStep > 0 && applied != nil {
		for _, p := range applied.Policies {
			if p != nil && p.ID == delivery.EscalationPolicyID {
				msg = fmt.Sprintf("ESCALATION step %d (%s): %s is still DOWN and unacknowledged", delivery.EscalationStep, p.Name, monitorName)
				break
			}
		}
	}

	if ackURL != "" && delivery.CheckStatus == domain.StatusDown && eventKind != domain.DeliveryEventIncidentSummary {
		msg = msg + "\nAcknowledge: " + ackURL
	}

	tags := make(map[string]string)
	if applied != nil {
		for _, a := range applied.Assignments {
			if a.Monitor.ID == delivery.MonitorID {
				for _, tag := range a.Tags {
					tags[tag.Name] = tag.Value
				}
			}
		}
	} else if c.tagReader != nil {
		if details, err := c.tagReader.TagsForMonitor(ctx, delivery.MonitorID); err == nil {
			for _, t := range details {
				if t.Name != "" {
					tags[t.Name] = t.Value
				}
			}
		}
	}

	alert := domain.AlertContext{
		AlertScope: domain.AlertScopeMonitor,
		ProbeID:    delivery.ProbeID, AssignmentGeneration: delivery.AssignmentGeneration, DeliveryScope: domain.IncidentScopeRegional,
		SourceAlertID:      delivery.SourceAlertID,
		MonitorID:          delivery.MonitorID,
		MonitorName:        monitorName,
		MonitorType:        monitorType,
		MonitorTarget:      monitorTarget,
		MonitorDescription: monitorDesc,
		MonitorOwner:       monitorOwner,
		Status:             delivery.CheckStatus,
		PreviousStatus:     domain.StatusUp,
		Message:            msg,
		CheckOutput:        delivery.CheckOutput,
		Duration:           duration,
		StartedAt:          startedAt,
		Tags:               tags,
		EventKind:          eventKind,
		AckURL:             ackURL,
	}

	if delivery.CheckStatus == domain.StatusUp || delivery.EscalationStep > 0 {
		alert.PreviousStatus = domain.StatusDown
	}

	// Apply template and target policies if notif is provided.
	if notif != nil {
		alert = applyAckURLPolicy(notif, alert)
		includeTarget := domain.DefaultIncludeTarget
		if applied != nil {
			for _, a := range applied.Assignments {
				if a.Monitor.ID == delivery.MonitorID {
					for _, link := range a.NotificationLinks {
						if link.NotificationID == notif.ID {
							includeTarget = link.IncludeTarget
						}
					}
				}
			}
		} else if c.monitorNotifs != nil {
			if links, err := c.monitorNotifs.ListByMonitor(ctx, delivery.MonitorID); err == nil {
				for _, l := range links {
					if l.NotificationID == notif.ID {
						includeTarget = l.IncludeTarget
						break
					}
				}
			}
		}
		alert = applyTargetPolicy(includeTarget, alert)

		if applied != nil && notif.TemplateID != nil {
			for _, template := range applied.Templates {
				if template.ID == *notif.TemplateID && template.Provider == notif.Type {
					alert.TemplateTitle = template.TitleTemplate
					alert.TemplateBody = template.BodyTemplate
					alert.TemplateConfig = template.Config
				}
			}
		} else if notif.TemplateID != nil && c.templates != nil {
			if tmpl, err := c.templates.GetByID(ctx, *notif.TemplateID); err == nil && tmpl != nil && tmpl.Provider == notif.Type {
				alert.TemplateTitle = tmpl.TitleTemplate
				alert.TemplateBody = tmpl.BodyTemplate
				alert.TemplateConfig = tmpl.Config
			}
		}
	}

	return alert
}

// resolveAckURL returns the acknowledge link of the open outage. A link is valid for a day,
// so a reminder about a longer outage gets a new one.
func (c *DeliveryOutboxConsumer) resolveAckURL(ctx context.Context, delivery domain.QueuedDelivery, notif *domain.Notification) string {
	if c.cfg.PublicURL == "" || delivery.ProbeID != domain.LocalProbeID || c.alerts == nil {
		return ""
	}
	now := c.now().UTC()
	valid := func(alert *domain.Alert) bool {
		return alert != nil && alert.AckToken != "" && !alert.AckTokenExpiresAt.IsZero() && now.Before(alert.AckTokenExpiresAt.UTC())
	}
	alert, err := c.alerts.GetOpenByMonitorID(ctx, delivery.MonitorID)
	if err != nil || alert == nil {
		return ""
	}
	if !valid(alert) {
		if delivery.CheckStatus != domain.StatusDown || alert.Status != domain.AlertStatusFiring || alert.AckToken == "" ||
			notif == nil || !notif.IncludeAckURL {
			return ""
		}
		alert, err = rotateAlertAckToken(ctx, c.alerts, alert, now)
		if errors.Is(err, ports.ErrConflict) {
			// The same reminder for another channel was faster. Both get its link.
			alert, err = c.alerts.GetOpenByMonitorID(ctx, delivery.MonitorID)
		}
		if err != nil || !valid(alert) {
			slog.Error("delivery consumer: renew acknowledge link failed", "monitor_id", delivery.MonitorID, "error", err)
			return ""
		}
	}
	return strings.TrimRight(c.cfg.PublicURL, "/") + "/ack/" + alert.AckToken
}

// CalculateBackoff returns bounded exponential backoff for delivery retry attempts.
func CalculateBackoff(attempt int64) time.Duration {
	switch attempt {
	case 1:
		return 15 * time.Second
	case 2:
		return 1 * time.Minute
	case 3:
		return 4 * time.Minute
	case 4:
		return 15 * time.Minute
	default:
		return 30 * time.Minute
	}
}

// ClassifyDeliveryError converts arbitrary provider errors into bounded,
// redacted snake_case diagnostic codes. It never returns raw error messages
// or strings containing potential secrets/URLs/tokens.
func ClassifyDeliveryError(err error) (code string, transient bool) {
	if err == nil {
		return "", false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return domain.ErrCodeNetworkTimeout, true
	}
	var refused *domain.ProviderError
	if errors.As(err, &refused) {
		return refused.Code, refused.Transient
	}
	// An address can hold any word, so a failed connection is recognized by its type.
	var network net.Error
	if errors.As(err, &network) {
		if network.Timeout() {
			return domain.ErrCodeNetworkTimeout, true
		}
		return domain.ErrCodeConnectionRefused, true
	}
	s := strings.ToLower(err.Error())
	has := func(words ...string) bool {
		return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(s, word) })
	}
	switch {
	case has("tls: ", "x509: "): // a certificate's text can hold any word as well
		return domain.ErrCodeProviderError, true
	case has("timeout", "deadline"):
		return domain.ErrCodeNetworkTimeout, true
	case has("connection refused", "connection reset", "dial"):
		return domain.ErrCodeConnectionRefused, true
	case has("rate limit", "too many requests"):
		return domain.ErrCodeRateLimited, true
	case has("unauthorized", "forbidden", "authentication"):
		return domain.ErrCodeAuthFailed, false
	case has("bad request", "invalid"):
		return domain.ErrCodeBadRequest, false
	case has("bad gateway", "service unavailable"):
		return domain.ErrCodeProviderServerError, true
	default:
		return domain.ErrCodeProviderError, true
	}
}
