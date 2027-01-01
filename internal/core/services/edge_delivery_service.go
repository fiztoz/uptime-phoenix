package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// EdgeDeliveryService sends only durable source work authorized by the current
// accepted graph. It has no hub repository or hub-reachability dependency.
type EdgeDeliveryService struct {
	watchdog *ProbeWatchdogDeliveryService
	outbox   ports.EdgeDeliveryRepository
	configs  ports.EdgeConfigReader
	checks   ports.EdgeCheckRepository
	cron     ports.CronEvaluator
	sender   func(string) (ports.NotificationSender, bool)
	now      func() time.Time
	logger   *slog.Logger

	escalateAfter time.Time // no escalation step before this time
}

const (
	// escalationRetryTime is the wait after an escalation step could not be stored.
	escalationRetryTime = 5 * time.Second
	// edgeDeliveryWorkers is how many channels get an alert at the same time.
	edgeDeliveryWorkers = 16
)

// NewEdgeDeliveryService wires immutable config reads and actual provider lookup.
func NewEdgeDeliveryService(outbox ports.EdgeDeliveryRepository, configs ports.EdgeConfigReader, checks ports.EdgeCheckRepository, cron ports.CronEvaluator, sender func(string) (ports.NotificationSender, bool)) *EdgeDeliveryService {
	return &EdgeDeliveryService{outbox: outbox, configs: configs, checks: checks, cron: cron, sender: sender, now: time.Now, logger: slog.Default()}
}

// SetLogger replaces the delivery outcome logger (slog.Default by default).
func (s *EdgeDeliveryService) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
	}
}

// SetWatchdog attaches probe-scoped delivery reconciliation before Run.
func (s *EdgeDeliveryService) SetWatchdog(watchdog *ProbeWatchdogDeliveryService) {
	s.watchdog = watchdog
}

// ProcessNext claims and sends one delivery. Failed persistence is returned, never
// reported as sent. Run sends to several channels at the same time instead.
func (s *EdgeDeliveryService) ProcessNext(ctx context.Context, probeID string) (bool, error) {
	item, advanced, err := s.claimNext(ctx, probeID, nil)
	if err != nil || item == nil {
		return advanced, err
	}
	return true, s.process(ctx, *item)
}

// claimNext claims the longest due delivery that is not for a busy channel. It returns nil
// if there is none, or if it stored due escalation steps instead. Those come first. If one
// can't be stored, for example because the queue is full, the alerts that wait already are
// sent before the next try.
func (s *EdgeDeliveryService) claimNext(ctx context.Context, probeID string, busy []int64) (item *domain.QueuedDelivery, advanced bool, err error) {
	if now := s.now(); !now.Before(s.escalateAfter) {
		advanced, err := s.advanceDueEscalations(ctx, probeID)
		if err != nil {
			s.escalateAfter = now.Add(escalationRetryTime)
		}
		if err != nil || advanced {
			return nil, advanced, err
		}
	}
	item, err = s.outbox.ClaimEdgeDelivery(ctx, probeID, s.now().UTC(), time.Minute, busy)
	return item, false, err
}

// advanceDueEscalations commits the due rung of every incident. The following loop
// claims the intents they queued. One that fails doesn't hold up the others; the first
// error is returned.
func (s *EdgeDeliveryService) advanceDueEscalations(ctx context.Context, probeID string) (bool, error) {
	if s.checks == nil {
		return false, nil
	}
	now := s.now().UTC()
	due, err := s.checks.ListDueEscalations(ctx, now, 100)
	if err != nil || len(due) == 0 {
		return false, err
	}
	config, err := s.configs.Load(ctx)
	if err != nil {
		return false, err
	}
	if config == nil || config.Metadata.ProbeID != probeID {
		return false, domain.ErrValidation
	}
	advanced := false
	for _, incident := range due {
		done, stepErr := s.advanceEscalation(ctx, probeID, config, incident, now)
		if ctx.Err() != nil {
			return advanced, ctx.Err()
		}
		if stepErr != nil && err == nil {
			err = fmt.Errorf("escalation step of monitor %d: %w", incident.MonitorID, stepErr)
		}
		advanced = advanced || done
	}
	return advanced, err
}

// advanceEscalation commits one due rung. A stale version means a check or
// acknowledgement won the race; the next pass reads the committed incident.
func (s *EdgeDeliveryService) advanceEscalation(ctx context.Context, probeID string, config *domain.EdgeResolvedConfig, current domain.RegionalIncident, now time.Time) (bool, error) {
	expected := current.TransitionVersion
	var assignment *domain.EdgeResolvedAssignment
	for n := range config.Assignments {
		a := &config.Assignments[n]
		if a.Monitor != nil && a.Monitor.ID == current.MonitorID && a.Generation == current.AssignmentGeneration && a.Monitor.Active {
			assignment = a
			break
		}
	}
	var policy *domain.EscalationPolicy
	if assignment != nil && assignment.EscalationPolicyID != nil && *assignment.EscalationPolicyID == current.EscalationPolicyID {
		policy = config.Policies[current.EscalationPolicyID]
	}
	step, changed := domain.AdvanceAvailabilityEscalation(&current, policy, config.Metadata.Revision, now)
	if !changed {
		return false, nil
	}
	var intents []domain.DeliveryIntent
	message := ""
	if step != nil && assignment != nil && assignment.Monitor != nil {
		message = fmt.Sprintf("ESCALATION step %d (policy %d): %s is still DOWN and unacknowledged", step.StepOrder, current.EscalationPolicyID, assignment.Monitor.Name)
		for _, id := range step.NotificationIDs {
			channel, exists := config.Channels[id]
			if !exists || channel.Notification == nil || !channel.Notification.Active || channel.Version != config.Metadata.Revision {
				continue
			}
			deliveryID, err := newUUIDv4()
			if err != nil {
				return false, err
			}
			intents = append(intents, domain.DeliveryIntent{DeliveryID: deliveryID, SourceAlertID: current.SourceAlertID, SourceTransitionVersion: current.TransitionVersion, ProbeID: probeID, NotificationID: id, NotificationVersion: channel.Version, EventKind: domain.DeliveryEventStatusChange, AvailableAt: now, EscalationPolicyID: current.EscalationPolicyID, EscalationStep: step.StepOrder})
		}
	}
	err := s.checks.CommitEscalationAdvance(ctx, expected, current, intents, message, now)
	if errors.Is(err, ports.ErrStaleLocalState) {
		return false, nil
	}
	return err == nil, err
}

func (s *EdgeDeliveryService) process(ctx context.Context, item domain.QueuedDelivery) error {
	if item.EventKind == domain.DeliveryEventProbeConnection && s.watchdog != nil {
		return s.watchdog.Process(ctx, item)
	}
	return retryMovedDeliveryConfig(func() error { return s.deliver(ctx, item) })
}

func (s *EdgeDeliveryService) deliver(ctx context.Context, item domain.QueuedDelivery) error {
	claim := domain.DeliveryClaim{DeliveryID: item.DeliveryID, ProbeID: item.ProbeID, Attempt: item.Attempt, LeaseToken: item.LeaseToken}
	finish := func(status, code string, retry time.Time) error {
		if err := s.outbox.FinishDelivery(ctx, claim, domain.DeliveryResult{Status: status, ErrorCode: code, At: s.now().UTC(), RetryAt: retry}); err != nil {
			return err
		}
		s.logOutcome(ctx, item, status, code)
		return nil
	}
	config, err := s.configs.Load(ctx)
	if err != nil {
		return err
	}
	if config == nil || config.Metadata.ProbeID != item.ProbeID {
		return domain.ErrValidation
	}
	var assignment *domain.EdgeResolvedAssignment
	for n := range config.Assignments {
		a := &config.Assignments[n]
		if a.Monitor != nil && a.Monitor.ID == item.MonitorID && a.Generation == item.AssignmentGeneration && a.Monitor.Active {
			assignment = a
			break
		}
	}
	channel, exists := config.Channels[item.NotificationID]
	if assignment == nil || !exists || channel.Notification == nil || !channel.Notification.Active || !alertKindEnabled(assignment.Monitor, item) {
		return finish(domain.DeliveryStatusSuperseded, "", time.Time{})
	}
	linked, includeTarget := false, false
	if item.EscalationStep > 0 {
		linked = escalationStepAuthorized(config, assignment, item)
		includeTarget = true
	} else {
		for _, link := range assignment.NotificationLinks {
			if link.NotificationID == item.NotificationID {
				linked, includeTarget = true, link.IncludeTarget
				break
			}
		}
	}
	maintenance, err := EdgeMaintenanceActive(config, *assignment, s.cron, s.now().UTC())
	if err != nil {
		return err
	}
	if !linked || maintenance {
		return finish(domain.DeliveryStatusSuperseded, "", time.Time{})
	}
	evidence, err := s.checks.ReadEdgeEvidence(ctx, item.MonitorID, item.AssignmentGeneration)
	if err != nil {
		return err
	}
	// A later escalation rung keeps the incident firing and must not cancel the
	// direct notification or an earlier rung that is still leased. Acknowledgement
	// and recovery leave the firing status, which is what supersedes them.
	if followsOutage(item) && (evidence.Incident == nil || evidence.Incident.SourceAlertID != item.SourceAlertID || evidence.Incident.Status != domain.AlertStatusFiring) {
		return finish(domain.DeliveryStatusSuperseded, "", time.Time{})
	}
	// Last, because it may have to read retained configurations.
	unchanged, err := deliveryChannelUnchanged(ctx, s.configs, config, item.NotificationID, item.NotificationVersion)
	if err != nil {
		return err
	}
	if !unchanged {
		return finish(domain.DeliveryStatusSuperseded, "", time.Time{})
	}
	provider, ok := s.sender(channel.Notification.Type)
	if !ok || provider == nil {
		return finish(domain.DeliveryStatusFailed, domain.ErrCodeUnknownSenderType, time.Time{})
	}
	// Authorization and provider I/O share one deadline; storage delay cannot
	// consume the lease budget and then start a fresh ten-second send window.
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stored, err := s.outbox.AuthorizeEdgeDelivery(sendCtx, claim, config.Metadata, 10*time.Second)
	if errors.Is(err, ports.ErrStaleLocalState) {
		return errDeliveryConfigMoved
	}
	if err != nil {
		return err
	}
	if stored == nil {
		return finish(domain.DeliveryStatusSuperseded, "", time.Time{})
	}
	if stored.EventKind == domain.DeliveryEventCertificateExpiry && !domain.ValidEdgeCertAlertContent(stored.Certificate) {
		// Storage handed out certificate work it cannot render. Fail loudly instead
		// of sending a zero-threshold alert or silently marking it delivered.
		return fmt.Errorf("certificate delivery %s has no renderable snapshot", stored.DeliveryID)
	}
	if stored.EventKind == domain.DeliveryEventCapacityCondition && !domain.ValidEdgeConditionAlertContent(stored.Condition) {
		return fmt.Errorf("capacity delivery %s has no renderable snapshot", stored.DeliveryID)
	}
	alert := edgeAlertContext(*stored, *assignment, config, channel.Notification, includeTarget, s.now().UTC())
	// Edge delivery runs only on a remote probe, which the operator deploys
	// into the network it serves: deliveries get the always-blocked floor only
	// (see domain.OutboundTrustAdmin and netguard).
	err = provider.Send(domain.WithOutboundTrust(sendCtx, domain.OutboundTrustProbe), channel.Notification.Config, alert)
	cancel()
	journal, _ := s.outbox.(ports.SourceProviderAttemptJournal)
	if releaseErr := finishProviderAttempt(ctx, journal, stored.ProviderAttemptID, err); releaseErr != nil {
		return releaseErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return finish(domain.DeliveryStatusSent, "", time.Time{})
	}
	code, retryable := ClassifyDeliveryError(err)
	if retryable && item.Attempt < 5 {
		return finish(domain.DeliveryStatusRetrying, code, s.now().UTC().Add(CalculateBackoff(item.Attempt)))
	}
	return finish(domain.DeliveryStatusFailed, code, time.Time{})
}

// logOutcome records one finished regional delivery attempt (#125). It logs
// ids and the classified error code only: the raw provider error can carry
// URLs or credentials from the channel config.
func (s *EdgeDeliveryService) logOutcome(ctx context.Context, item domain.QueuedDelivery, status, code string) {
	level := slog.LevelInfo
	if status == domain.DeliveryStatusFailed || status == domain.DeliveryStatusRetrying {
		level = slog.LevelWarn
	}
	attrs := []slog.Attr{
		slog.String("delivery_id", item.DeliveryID),
		slog.String("probe_id", item.ProbeID),
		slog.Int64("monitor_id", item.MonitorID),
		slog.Int64("notification_id", item.NotificationID),
		slog.Int64("attempt", item.Attempt),
		slog.String("status", status),
	}
	if code != "" {
		attrs = append(attrs, slog.String("error_code", code))
	}
	s.logger.LogAttrs(ctx, level, "regional alert delivery finished", attrs...)
}

// followsOutage reports whether an alert is only true while its monitor's outage
// is open. A certificate or capacity alert can be raised by a check that also
// reports the monitor DOWN, but it belongs to its own incident, which
// AuthorizeEdgeDelivery verifies.
func followsOutage(item domain.QueuedDelivery) bool {
	switch item.EventKind {
	case domain.DeliveryEventCertificateExpiry, domain.DeliveryEventCapacityCondition:
		return false
	default:
		return item.CheckStatus == domain.StatusDown
	}
}

// alertKindEnabled reports whether the monitor still asks for this kind of
// alert. The incident cannot answer that: turning off certificate alerts leaves
// a certificate incident open, and turning off a capacity check closes its
// incident only at the next check. Configuration-as-code keeps old settings when
// it changes a monitor's type, so a setting only counts for the type that uses it.
func alertKindEnabled(m *domain.Monitor, item domain.QueuedDelivery) bool {
	switch item.EventKind {
	case domain.DeliveryEventCertificateExpiry:
		return m.Type == "http" && m.CertExpiryNotify
	case domain.DeliveryEventCapacityCondition:
		// Work without its snapshot is not judged here, so it still fails loudly.
		return item.Condition == nil || capacityCheckEnabled(m, item.Condition.Kind)
	default:
		return true
	}
}

// capacityCheckEnabled reports whether the monitor runs this capacity check.
func capacityCheckEnabled(m *domain.Monitor, kind string) bool {
	return m.Type == "database" && ConditionKindEnabled(m.Config, kind)
}

func escalationStepAuthorized(config *domain.EdgeResolvedConfig, assignment *domain.EdgeResolvedAssignment, item domain.QueuedDelivery) bool {
	if assignment.EscalationPolicyID == nil || *assignment.EscalationPolicyID != item.EscalationPolicyID {
		return false
	}
	policy := config.Policies[item.EscalationPolicyID]
	if policy == nil || !policy.Enabled {
		return false
	}
	for _, step := range policy.Steps {
		if step.StepOrder != item.EscalationStep {
			continue
		}
		for _, id := range step.NotificationIDs {
			if id == item.NotificationID {
				return true
			}
		}
	}
	return false
}

func edgeAlertContext(item domain.QueuedDelivery, a domain.EdgeResolvedAssignment, config *domain.EdgeResolvedConfig, channel *domain.Notification, includeTarget bool, at time.Time) domain.AlertContext {
	m := a.Monitor
	end := at
	if item.ResolvedAt != nil {
		end = *item.ResolvedAt
	}
	alert := domain.AlertContext{AlertScope: domain.AlertScopeMonitor, SourceAlertID: item.SourceAlertID, ProbeID: item.ProbeID, ProbeName: config.Probe.Name, ProbeLocation: config.Probe.Location, AssignmentGeneration: item.AssignmentGeneration, DeliveryScope: domain.IncidentScopeRegional, MonitorID: m.ID, MonitorName: m.Name, MonitorType: m.Type, MonitorTarget: m.Target(), MonitorDescription: m.Description, MonitorOwner: a.EffectiveOwner, Status: item.CheckStatus, PreviousStatus: domain.StatusUp, Message: item.CheckOutput, CheckOutput: item.CheckOutput, Duration: max(time.Duration(0), end.Sub(item.StartedAt)), StartedAt: item.StartedAt.UTC(), EventKind: item.EventKind, Tags: make(map[string]string)}
	if item.CheckStatus == domain.StatusUp {
		alert.PreviousStatus = domain.StatusDown
	}
	if item.EventKind == domain.DeliveryEventIncidentSummary && item.ResolvedAt != nil {
		alert.Message = fmt.Sprintf("%s was DOWN from %s to %s (recovered)", m.Name,
			item.StartedAt.UTC().Format(time.RFC3339Nano), item.ResolvedAt.UTC().Format(time.RFC3339Nano))
	}
	for _, tag := range a.Tags {
		alert.Tags[tag.Name] = tag.Value
	}
	if channel.TemplateID != nil {
		if template := config.Templates[*channel.TemplateID]; template != nil && template.Provider == channel.Type {
			alert.TemplateTitle, alert.TemplateBody, alert.TemplateConfig = template.TitleTemplate, template.BodyTemplate, template.Config
		}
	}
	if item.EventKind == domain.DeliveryEventCertificateExpiry {
		// Render from the snapshot committed with the intent, never from a value
		// re-derived at send time: a retried alert must report the threshold it was
		// actually raised for, and a later clock or renewed certificate must not
		// silently rewrite history. AuthorizeEdgeDelivery already rejected a row
		// without its snapshot, so certificate rendering never sees zero fields.
		if content := item.Certificate; domain.ValidEdgeCertAlertContent(content) {
			expiry := content.NotAfter.UTC()
			alert.EventKind = domain.AlertEventCertificateExpiry
			alert.Message = content.Message
			alert.CertThreshold = content.Threshold
			alert.CertDaysRemaining = content.DaysRemaining
			alert.CertIssuer = content.Issuer
			alert.CertNotAfter = &expiry
			// A certificate alert is not an availability transition. Pin both sides of
			// the status pair to the monitor's live state so no renderer can turn a
			// paging alert into a false "recovered" or "is DOWN" headline.
			alert.Status, alert.PreviousStatus = domain.StatusUp, domain.StatusUp
		}
	}
	if item.EventKind == domain.DeliveryEventCapacityCondition {
		// Render from the committed snapshot under the same rules: a retried
		// capacity page reports the state it was raised for, and the status pair is
		// pinned so no renderer fakes an outage or a recovery headline.
		if content := item.Condition; domain.ValidEdgeConditionAlertContent(content) {
			alert.EventKind = domain.AlertEventCapacityCondition
			alert.Message = content.Message
			alert.ConditionKind = content.Kind
			alert.ConditionState = content.State
			alert.ConditionPreviousState = content.PreviousState
			alert.ConditionUsed = content.Used
			alert.ConditionLimit = content.Limit
			alert.ConditionPercent = content.Percent
			alert.ConditionThreshold = content.Threshold
			alert.ConditionUnit = content.Unit
			alert.ConditionResource = content.Resource
			alert.ConditionScope = content.Scope
			alert.ConditionSource = content.Source
			observedAt := content.ObservedAt.UTC()
			alert.ConditionObservedAt = &observedAt
			alert.Status, alert.PreviousStatus = domain.StatusUp, domain.StatusUp
		}
	}
	return applyTargetPolicy(includeTarget, alert)
}

// Run processes source work until shutdown. A bounded pause on storage failures
// avoids a busy loop; callers receive errors through the supplied diagnostic hook.
func (s *EdgeDeliveryService) Run(ctx context.Context, probeID string, report func(error)) {
	s.RunUntilQuiesced(ctx, nil, probeID, report)
}

type finishedEdgeDelivery struct {
	channel int64
	err     error
}

// RunUntilQuiesced stops new claims when quiesce closes and lets admitted
// attempts finish under ctx. Cancel ctx to bound the completion grace.
//
// Each channel gets one alert at a time, in order, and no channel waits for another, so one
// that hangs delays only its own alerts. An alert is claimed when it can be sent at once: its
// lease never runs while it waits for the alerts before it.
func (s *EdgeDeliveryService) RunUntilQuiesced(ctx context.Context, quiesce <-chan struct{}, probeID string, report func(error)) {
	busy := map[int64]bool{}
	finished := make(chan finishedEdgeDelivery)
	canceled := ctx.Done()
	stopping := false
	var pause <-chan time.Time // no claim before this; nil if there may be work
	failed := false            // the pause follows an error, so a finished send doesn't end it
	// wait starts a pause after an error, or after nothing was due (nil).
	wait := func(err error) {
		if err != nil && !errors.Is(err, context.Canceled) && report != nil {
			report(err)
		}
		if !failed {
			pause, failed = time.After(time.Second), err != nil
		}
	}
	for {
		select {
		case <-quiesce:
			stopping, quiesce = true, nil
		case <-canceled:
			stopping, canceled = true, nil
		default:
		}
		if stopping && len(busy) == 0 {
			return
		}
		if !stopping && pause == nil && len(busy) < edgeDeliveryWorkers {
			item, advanced, err := s.claimNext(ctx, probeID, slices.Collect(maps.Keys(busy)))
			switch {
			case item != nil:
				busy[item.NotificationID] = true
				go func() { finished <- finishedEdgeDelivery{item.NotificationID, s.process(ctx, *item)} }()
			case err != nil || !advanced:
				wait(err)
			}
			continue
		}
		select {
		case done := <-finished:
			delete(busy, done.channel)
			if done.err != nil {
				wait(done.err)
			} else if !failed {
				pause = nil
			}
		case <-pause:
			pause, failed = nil, false
		case <-quiesce:
			stopping, quiesce = true, nil
		case <-canceled:
			stopping, canceled = true, nil
		}
	}
}
