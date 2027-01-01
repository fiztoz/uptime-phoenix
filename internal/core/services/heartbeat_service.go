package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// certAlertEvaluator evaluates certificate-expiry alerts after a check.
// Satisfied by *CertificateAlertService. Optional.
type certAlertEvaluator interface {
	OnCheck(ctx context.Context, monitor *domain.Monitor, metadata map[string]string)
}

type monitorConditionEvaluator interface {
	OnCheck(ctx context.Context, monitor *domain.Monitor, observations []domain.ConditionObservation)
}

type assignmentCertAlertEvaluator interface {
	OnAssignmentCheck(context.Context, *domain.Monitor, string, int64, map[string]string) error
}

type assignmentConditionEvaluator interface {
	OnAssignmentCheck(context.Context, *domain.Monitor, string, int64, []domain.ConditionObservation) error
}

// HeartbeatService handles heartbeat recording and status transition evaluation.
type HeartbeatService struct {
	heartbeats    ports.HeartbeatRepository
	bus           ports.EventBus
	dispatcher    ports.NotificationDispatcher
	tlsInfo       ports.TLSInfoRepository
	certAlert     certAlertEvaluator
	conditions    monitorConditionEvaluator
	assignments   ports.MonitorProbeAssignmentRepository
	regional      ports.LocalHeartbeatRecorder
	settings      ports.LocalCheckSettingsReader
	projector     overallHealthProjector
	aggregate     AggregateStatusReader
	maintenance   maintenanceChecker
	monitorNotifs ports.MonitorNotificationRepository
	historyClear  ports.HistoryClearStore
	turns         sync.Map // By monitor ID, see takeTurn.
}

type overallHealthProjector interface {
	ProjectCurrent(ctx context.Context, monitorID int64, now time.Time) error
}

// NewHeartbeatService creates a new HeartbeatService.
func NewHeartbeatService(heartbeats ports.HeartbeatRepository, bus ports.EventBus) *HeartbeatService {
	return &HeartbeatService{heartbeats: heartbeats, bus: bus}
}

// SetDispatcher attaches a notification dispatcher so confirmed status
// transitions fire alerts. Optional: when nil, no notifications are dispatched
// (e.g. in API-only mode or in tests).
func (s *HeartbeatService) SetDispatcher(d ports.NotificationDispatcher) {
	s.dispatcher = d
}

// SetTLSInfoRepo attaches a TLS info repository so HTTPS checks can persist
// certificate metadata. Optional: when nil, TLS info is not stored.
func (s *HeartbeatService) SetTLSInfoRepo(repo ports.TLSInfoRepository) {
	s.tlsInfo = repo
}

// SetCertAlert attaches a certificate-expiry alert evaluator. Optional: when
// nil, no certificate alerts fire. Runs in the owning worker after TLS info is
// persisted so threshold state is available across restarts.
func (s *HeartbeatService) SetCertAlert(e certAlertEvaluator) {
	s.certAlert = e
}

// SetConditionEvaluator attaches auxiliary condition persistence and alerting.
// It runs in the owning worker, like certificate alerts, to avoid Redis fan-out
// duplicates in split mode.
func (s *HeartbeatService) SetConditionEvaluator(e monitorConditionEvaluator) {
	s.conditions = e
}

// SetRegionalRecorder attaches atomic local heartbeat/regional persistence and
// stream-wide sequence allocation. When nil, Record keeps the legacy heartbeat
// path. The recorder performs no notification I/O.
func (s *HeartbeatService) SetRegionalRecorder(assignments ports.MonitorProbeAssignmentRepository, regional ports.LocalHeartbeatRecorder) {
	s.assignments = assignments
	s.regional = regional
}

// SetCheckSettings attaches the hub's applied settings. Every result is then stored under
// the revision that is active by the time it is stored. Optional: when nil, monitors have
// no settings revisions.
func (s *HeartbeatService) SetCheckSettings(settings ports.LocalCheckSettingsReader) {
	s.settings = settings
}

// SetHistoryClearStore attaches the authorized clear-history action. When set
// (the composition root always sets it), ClearHistory removes the monitor's
// whole history scope — raw heartbeats, regional observations, rollups and
// materialized windows — and installs the watermarks that fence replay. When
// nil (minimal compositions and older tests), ClearHistory keeps the legacy
// heartbeat-row delete.
func (s *HeartbeatService) SetHistoryClearStore(store ports.HistoryClearStore) {
	s.historyClear = store
}

// SetMaintenance attaches schedule evaluation for Record. Optional: when nil,
// Record keeps the caller's status. The scheduler still skips the checker
// during a window; this makes push/API recording follow the same rule.
func (s *HeartbeatService) SetMaintenance(m maintenanceChecker) {
	s.maintenance = m
}

// SetOverallProjector attaches overall snapshot materialization. Optional: when
// nil, Record keeps heartbeat and regional writes without a current projection.
func (s *HeartbeatService) SetOverallProjector(p overallHealthProjector) {
	s.projector = p
}

// SetAggregateStatus publishes the overall policy status beside a local check
// when the monitor is assigned to a remote probe. Optional.
func (s *HeartbeatService) SetAggregateStatus(r AggregateStatusReader) {
	s.aggregate = r
}

// SetMonitorNotificationRepo attaches monitor-notification link retrieval so
// availability status transitions can enqueue delivery outbox intents atomically.
func (s *HeartbeatService) SetMonitorNotificationRepo(repo ports.MonitorNotificationRepository) {
	s.monitorNotifs = repo
}

// Record saves a heartbeat from a check result and evaluates status transitions.
// It fetches the previous heartbeat before saving to detect status changes.
// DownCount is incremented on DOWN status and reset to 0 on UP status.
func (s *HeartbeatService) Record(ctx context.Context, monitor *domain.Monitor, result ports.CheckResult) error {
	_, err := s.RecordCheck(ctx, monitor, result)
	return err
}

// RecordCheck is Record for callers that also need the effective status, after
// retry confirmation and maintenance. Schedulers use it to pace the next check.
// The status is only meaningful when the error is nil.
func (s *HeartbeatService) RecordCheck(ctx context.Context, monitor *domain.Monitor, result ports.CheckResult) (domain.Status, error) {
	result = storableResult(result)
	latency := clampLatencyMs(result.LatencyMs)
	duration := clampLatencyMs(result.DurationMs)
	if duration == 0 {
		duration = latency
	}
	now := time.Now().UTC()
	hb := &domain.Heartbeat{
		MonitorID:            monitor.ID,
		ProbeID:              domain.LocalProbeID,
		Status:               result.Status,
		Time:                 now,
		ReceivedAt:           now,
		Msg:                  domain.StorableText(domain.RedactURLCredentialsInText(result.Message, monitor.Config), maxCheckMessage),
		Ping:                 latency,
		Duration:             duration,
		ConfigRevision:       result.ConfigRevision,
		AssignmentGeneration: result.AssignmentGeneration,
	}

	inMaintenance := false
	if s.maintenance != nil {
		if active, err := s.maintenance.IsActive(ctx, monitor.ID); err == nil {
			inMaintenance = active
		}
	}
	current := *monitor // Takes the settings that apply when the result is stored.
	monitor = &current
	hb, oldStatus, err := s.persistCheck(ctx, monitor, hb, result.Status, inMaintenance, result.LeaseFence)
	if err != nil {
		return domain.StatusUnknown, err
	}
	generation, transitioned := hb.AssignmentGeneration, hb.Important

	if s.projector != nil {
		if err := s.projector.ProjectCurrent(ctx, monitor.ID, hb.Time); err != nil {
			return domain.StatusUnknown, fmt.Errorf("heartbeat service: project overall health: %w", err)
		}
	}
	var overall *domain.Status
	var projectionVersion int64
	if s.aggregate != nil {
		got, err := s.aggregate.StatusForMonitors(ctx, []int64{monitor.ID}, hb.Time)
		if err != nil {
			slog.Error("heartbeat service: overall status failed", "monitor_id", monitor.ID, "error", err)
		} else if status, ok := got[monitor.ID]; ok {
			overall = &status
		}
	}
	if overall != nil {
		if reader, ok := s.aggregate.(interface {
			StoredVersion(context.Context, int64) (int64, error)
		}); ok {
			version, err := reader.StoredVersion(ctx, monitor.ID)
			if err != nil {
				slog.Error("heartbeat service: projection version failed", "monitor_id", monitor.ID, "error", err)
			} else {
				projectionVersion = version
			}
		}
	}

	// Persist TLS certificate info when present (best-effort).
	if s.tlsInfo != nil {
		repo := s.tlsInfo
		if factory, ok := repo.(ports.RegionalTLSInfoRepository); ok && generation > 0 {
			scoped, err := factory.ForAssignment(domain.LocalProbeID, generation)
			if err != nil {
				return domain.StatusUnknown, fmt.Errorf("bind local TLS state: %w", err)
			}
			repo = scoped
		}
		s.persistTLSInfo(ctx, repo, monitor.ID, result.Metadata)
	}

	// Certificate-expiry alerts (opt-in). Best-effort; never fail the heartbeat.
	// Runs in the owning worker so Redis EventBus fan-out cannot duplicate them.
	if s.certAlert != nil {
		if scoped, ok := s.certAlert.(assignmentCertAlertEvaluator); ok && generation > 0 {
			if err := scoped.OnAssignmentCheck(ctx, monitor, domain.LocalProbeID, generation, result.Metadata); err != nil {
				slog.Error("heartbeat service: certificate evaluation failed", "monitor_id", monitor.ID, "error", err)
			}
		} else {
			s.certAlert.OnCheck(ctx, monitor, result.Metadata)
		}
	}

	// Auxiliary conditions are persisted and notified independently from the
	// heartbeat status so capacity pressure never becomes fake downtime.
	if s.conditions != nil {
		if scoped, ok := s.conditions.(assignmentConditionEvaluator); ok && generation > 0 {
			if err := scoped.OnAssignmentCheck(ctx, monitor, domain.LocalProbeID, generation, result.Conditions); err != nil {
				slog.Error("heartbeat service: condition evaluation failed", "monitor_id", monitor.ID, "error", err)
			}
		} else {
			s.conditions.OnCheck(ctx, monitor, result.Conditions)
		}
	}

	// Publish heartbeat event (best-effort — never fail on bus.Publish).
	var heartbeatPayload any = hb
	if overall != nil {
		heartbeatPayload = domain.HeartbeatPublication{Heartbeat: hb, Overall: overall, ProjectionVersion: projectionVersion}
	}
	_ = s.bus.Publish(ctx, ports.Event{Type: "heartbeat", Payload: heartbeatPayload})

	// Publish status.change on first check and on every effective transition so the
	// dashboard moves off "pending" without requiring a prior heartbeat.
	var prev domain.Status
	if oldStatus != nil {
		prev = *oldStatus
	}
	if transitioned {
		change := map[string]any{
			"monitor_id": monitor.ID,
			"old_status": prev,
			"new_status": hb.Status,
			"monitor":    monitor,
		}
		if overall != nil {
			change["overall_status"] = *overall
		}
		if projectionVersion > 0 {
			change["projection_version"] = projectionVersion
		}
		_ = s.bus.Publish(ctx, ports.Event{
			Type:    "status.change",
			Payload: change,
		})
	}

	// Hand the heartbeat to the notification dispatcher (when wired). It decides
	// whether to alert — applying maintenance suppression, confirmed-transition
	// gating, and resend throttling. Called on every heartbeat (not just
	// transitions) so resend-while-down works. Runs in the monitor's owning
	// worker, so each transition alerts exactly once.
	if s.dispatcher != nil {
		s.dispatcher.OnHeartbeat(ctx, monitor, hb, oldStatus)
	}

	return hb.Status, nil
}

// ListByMonitor returns heartbeats for a monitor within a time range.
//
// The bounds are normalized to UTC because heartbeats are stored with a UTC
// wall-clock (see Record). A local-zoned bound would be written into the SQL as
// its local wall-clock, shifting the window by the server's UTC offset and
// silently hiding recent heartbeats. Normalizing here means a caller that passes
// time.Now() instead of time.Now().UTC() still gets the right rows.
func (s *HeartbeatService) ListByMonitor(ctx context.Context, monitorID int64, from, to time.Time) ([]*domain.Heartbeat, error) {
	return s.heartbeats.ListByMonitor(ctx, monitorID, from.UTC(), to.UTC())
}

// Chart aggregates the whole [from, to] window for the authenticated chart
// endpoint into bucketDur latency buckets plus at most intervalLimit newest
// downtime/unknown intervals. See LoadChart; bounds are normalized to UTC.
func (s *HeartbeatService) Chart(ctx context.Context, monitorID int64, from, to time.Time, bucketDur time.Duration, intervalLimit int) (ChartData, error) {
	return LoadChart(ctx, s.heartbeats, monitorID, from.UTC(), to.UTC(), bucketDur, intervalLimit)
}

// ListRecentByMonitor returns the newest `limit` heartbeats in [from, to].
//
// Prefers HeartbeatRecentReader so the database applies LIMIT. Test fakes that
// only implement ListByMonitor still work: we load the window and truncate
// here, newest first, with the id tie-break.
func (s *HeartbeatService) ListRecentByMonitor(ctx context.Context, monitorID int64, from, to time.Time, limit int) ([]*domain.Heartbeat, error) {
	from, to = from.UTC(), to.UTC()
	if limit <= 0 {
		return s.heartbeats.ListByMonitor(ctx, monitorID, from, to)
	}
	if recent, ok := s.heartbeats.(ports.HeartbeatRecentReader); ok {
		return recent.ListRecentByMonitor(ctx, monitorID, from, to, limit)
	}
	all, err := s.heartbeats.ListByMonitor(ctx, monitorID, from, to)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Time.Equal(all[j].Time) {
			return all[i].ID > all[j].ID
		}
		return all[i].Time.After(all[j].Time)
	})
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// ListRecentImportantByMonitor returns the newest `limit` status changes in
// [from, to], newest first. Repositories without HeartbeatImportantReader (test
// fakes) are filtered here over the full window.
func (s *HeartbeatService) ListRecentImportantByMonitor(ctx context.Context, monitorID int64, from, to time.Time, limit int) ([]*domain.Heartbeat, error) {
	from, to = from.UTC(), to.UTC()
	if reader, ok := s.heartbeats.(ports.HeartbeatImportantReader); ok {
		return reader.ListRecentImportantByMonitor(ctx, monitorID, from, to, limit)
	}
	all, err := s.heartbeats.ListByMonitor(ctx, monitorID, from, to)
	if err != nil {
		return nil, err
	}
	important := make([]*domain.Heartbeat, 0)
	for _, hb := range all {
		if hb.Important {
			important = append(important, hb)
		}
	}
	sort.SliceStable(important, func(i, j int) bool {
		if important[i].Time.Equal(important[j].Time) {
			return important[i].ID > important[j].ID
		}
		return important[i].Time.After(important[j].Time)
	})
	if limit > 0 && len(important) > limit {
		important = important[:limit]
	}
	return important, nil
}

// ListRecentBefore returns a bounded page strictly before (before, beforeID).
// It must be pushed to storage; loading and sorting the entire window would
// defeat the investigation endpoint's page limit.
func (s *HeartbeatService) ListRecentBefore(ctx context.Context, monitorID int64, from, to, before time.Time, beforeID int64, limit int) ([]*domain.Heartbeat, error) {
	reader, ok := s.heartbeats.(ports.HeartbeatCursorReader)
	if !ok {
		return nil, fmt.Errorf("heartbeat repository does not support cursors")
	}
	return reader.ListRecentBefore(ctx, monitorID, from.UTC(), to.UTC(), before.UTC(), beforeID, limit)
}

// ClearHistory removes a monitor's history evidence.
//
// With the clear-history store wired this is one deliberate, atomic deletion:
// raw heartbeats, regional observations, rollups and materialized history
// windows go together, and one clear-history watermark per active remote
// assignment fences replay so a restored hub, a restored edge snapshot or a
// replayed queue cannot resurrect what was cleared. Current state, incidents
// and delivery outcomes are not history and stay. Without the store wired it
// degrades to the legacy heartbeat-row delete.
func (s *HeartbeatService) ClearHistory(ctx context.Context, monitorID int64) error {
	if s.historyClear != nil {
		if _, err := s.historyClear.ClearMonitorHistory(ctx, monitorID, time.Now().UTC()); err != nil {
			return fmt.Errorf("heartbeat service: clear history: %w", err)
		}
		return nil
	}
	if err := s.heartbeats.DeleteByMonitor(ctx, monitorID); err != nil {
		return fmt.Errorf("heartbeat service: clear history: %w", err)
	}
	return nil
}

// DeleteOlderThan removes heartbeats older than before.
//
// The cutoff is normalized to UTC here so a caller that passes a local-zoned
// time cannot delete rows newer than intended (AGENTS.md rule 6). Repos also
// force .UTC() at the DB boundary as a second line of defense.
func (s *HeartbeatService) DeleteOlderThan(ctx context.Context, before time.Time) error {
	if err := s.heartbeats.DeleteOlderThan(ctx, before.UTC()); err != nil {
		return fmt.Errorf("heartbeat service: delete older than: %w", err)
	}
	return nil
}

func (s *HeartbeatService) localRegionalState(ctx context.Context, monitorID int64) (*domain.RegionalState, int64, error) {
	if s.regional == nil {
		return nil, 0, nil
	}
	generation := int64(1)
	if s.assignments != nil {
		set, err := s.assignments.GetByMonitorID(ctx, monitorID)
		if errors.Is(err, ports.ErrNotFound) {
			return nil, 0, nil
		}
		if err != nil {
			return nil, 0, fmt.Errorf("load local assignment: %w", err)
		}
		found := false
		for _, assignment := range set.Assignments {
			if assignment.ProbeID == domain.LocalProbeID {
				generation = assignment.Generation
				found = true
				break
			}
		}
		if !found {
			return nil, 0, fmt.Errorf("monitor has no active local assignment: %w", ports.ErrNotFound)
		}
	}
	state, err := s.regional.GetState(ctx, monitorID, domain.LocalProbeID)
	if errors.Is(err, ports.ErrNotFound) {
		return nil, generation, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("load local regional state: %w", err)
	}
	return state, generation, nil
}

// maxSettingsWait limits how long a result waits for settings that are saved but not
// applied. Meanwhile it occupies one of the hub's check slots.
const maxSettingsWait = 15 * time.Second

// persistCheck tries again when a concurrent check changed the retry state or when the
// settings changed. The observed result, its time and the assignment generation stay the
// same. A lease fence is likewise fixed: it was captured when the check was queued, and
// ErrStaleLease never retries — re-evaluation cannot restore expired or replaced worker
// authority.
//
// Settings can be saved and applied during a check. Its result is valid as long as the
// monitor is still checked in the same way, and it is stored under the settings that are
// active then. ErrSettingsChanged means that it is not valid anymore. persistCheck updates
// monitor to the settings it used.
func (s *HeartbeatService) persistCheck(ctx context.Context, monitor *domain.Monitor, input *domain.Heartbeat, raw domain.Status, maintenance bool, fence *domain.LeaseFence) (*domain.Heartbeat, *domain.Status, error) {
	const maxAttempts = 16
	generation := input.AssignmentGeneration
	settingsBy := time.Now().Add(maxSettingsWait)
	if s.settings != nil {
		done, err := s.takeTurn(ctx, monitor.ID)
		if err != nil {
			return nil, nil, err
		}
		defer done()
	}
	for attempt, stale := 0, 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		saved, oldStatus, err := s.persistAttempt(ctx, monitor, input, &generation, raw, maintenance, fence)
		switch {
		case errors.Is(err, ports.ErrStaleLocalState):
			if stale++; stale >= maxAttempts {
				return nil, nil, fmt.Errorf("local recording contention: %w", ports.ErrStaleLocalState)
			}
		case errors.Is(err, ports.ErrSettingsNotApplied) && time.Now().Before(settingsBy):
		default:
			return saved, oldStatus, err
		}
		if err := waitLocalHeartbeatRetry(ctx, attempt); err != nil {
			return nil, nil, err
		}
	}
}

// takeTurn keeps the results of a monitor in the order in which they arrived. A monitor can
// send its next result while the last one still waits for the settings. Stored the other way
// around, the monitor would stay down although it is up again.
func (s *HeartbeatService) takeTurn(ctx context.Context, monitorID int64) (done func(), err error) {
	value, _ := s.turns.LoadOrStore(monitorID, make(chan struct{}, 1))
	turn := value.(chan struct{}) // Whoever waits the longest is the next to send.
	select {
	case turn <- struct{}{}:
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// useCheckSettings takes over what to do with a result. Everything that the result depends
// on is the same in both.
func useCheckSettings(monitor *domain.Monitor, settings *domain.LocalCheckSettings) {
	current := settings.Monitor
	monitor.Name, monitor.Description, monitor.Owner = current.Name, current.Description, current.Owner
	monitor.Interval, monitor.RetryInterval, monitor.MaxRetries = current.Interval, current.RetryInterval, current.MaxRetries
	monitor.ResendInterval, monitor.CertExpiryNotify = current.ResendInterval, current.CertExpiryNotify
}

// persistAttempt stores nothing unless it returns a heartbeat. The first attempt sets the
// generation of a result without one.
func (s *HeartbeatService) persistAttempt(ctx context.Context, monitor *domain.Monitor, input *domain.Heartbeat, target *int64, raw domain.Status, maintenance bool, fence *domain.LeaseFence) (*domain.Heartbeat, *domain.Status, error) {
	state, generation, err := s.localRegionalState(ctx, monitor.ID)
	if err != nil {
		return nil, nil, err
	}
	if s.regional != nil {
		if *target <= 0 {
			*target = generation
		}
		if generation != *target {
			return nil, nil, fmt.Errorf("local assignment changed while recording: %w", ports.ErrSettingsChanged)
		}
	}
	configRevision := input.ConfigRevision
	var settings *domain.LocalCheckSettings
	if s.settings != nil && generation > 0 {
		if settings, err = s.settings.ReadLocalCheck(ctx, monitor.ID, generation, configRevision); err != nil {
			return nil, nil, fmt.Errorf("read the settings for a check result: %w", err)
		}
		useCheckSettings(monitor, settings)
		configRevision = settings.Revision
	}
	var previous *domain.RetryState
	var oldStatus *domain.Status
	expectedSeq := int64(0)
	if state != nil {
		expectedSeq = state.Seq
		if state.AssignmentGeneration == generation {
			previous = &domain.RetryState{Status: state.Status, DownCount: state.DownCount}
			status := state.Status
			oldStatus = &status
		}
	} else if generation <= 1 {
		// Legacy local evidence can seed the first regional state after upgrade.
		prevHB, prevErr := s.heartbeats.GetLatest(ctx, monitor.ID)
		if prevErr == nil && prevHB != nil && domain.NormalizeProbeID(prevHB.ProbeID) == domain.LocalProbeID && prevHB.AssignmentGeneration <= 1 {
			previous = &domain.RetryState{Status: prevHB.Status, DownCount: prevHB.DownCount}
			status := prevHB.Status
			oldStatus = &status
		}
	}
	hb := *input
	evaluation := EvaluateObservation(previous, raw, maintenance, monitor.MaxRetries)
	hb.Status, hb.DownCount, hb.Important = evaluation.State.Status, evaluation.State.DownCount, evaluation.Important
	if generation == 0 {
		if fence != nil {
			// A fenced result must commit where its authority is verified
			// atomically. The legacy save would silently drop the fence and
			// accept work from an expired or replaced lease, so fail closed.
			return nil, nil, fmt.Errorf("heartbeat service: fenced result requires the atomic local commit: %w", ports.ErrStaleLease)
		}
		if err := s.heartbeats.Save(ctx, &hb); err != nil {
			return nil, nil, fmt.Errorf("heartbeat service: save: %w", err)
		}
		return &hb, oldStatus, nil
	}
	legacyConfig := configRevision <= 0
	if legacyConfig {
		configRevision = 1
	}
	hb.AssignmentGeneration, hb.StreamID, hb.ConfigRevision = generation, domain.LocalStreamID, configRevision
	commit := domain.LocalHeartbeatCommit{Heartbeat: hb, RawStatus: raw, ExpectedStateSeq: expectedSeq, LegacyConfig: legacyConfig, LeaseFence: fence}
	if s.monitorNotifs != nil && (hb.Important || hb.Status == domain.StatusDown) {
		prev := domain.StatusUp
		if oldStatus != nil {
			prev = *oldStatus
		}
		cur := hb.Status
		if cur == domain.StatusDown {
			commit.Incident = &domain.RegionalIncident{
				ProbeID:              domain.LocalProbeID,
				MonitorID:            monitor.ID,
				AssignmentGeneration: generation,
				Scope:                domain.IncidentScopeRegional,
				SubjectKind:          domain.IncidentSubjectAvailability,
				Status:               domain.AlertStatusFiring,
				StartedAt:            hb.Time,
				Reason:               hb.Msg,
				ConfigRevision:       configRevision,
			}
			commit.Alert = &domain.Alert{
				ProbeID:              domain.LocalProbeID,
				AssignmentGeneration: generation,
				MonitorID:            monitor.ID,
				Status:               domain.AlertStatusFiring,
				Message:              fmt.Sprintf("%s is DOWN", monitor.Name),
				FiredAt:              hb.Time,
			}
			commit.ThrottleUpdate = true
			if prev == domain.StatusDown {
				commit.ResendInterval = time.Duration(monitor.ResendInterval) * time.Minute
			}
		} else if cur == domain.StatusUp {
			commit.Incident = &domain.RegionalIncident{
				ProbeID:              domain.LocalProbeID,
				MonitorID:            monitor.ID,
				AssignmentGeneration: generation,
				Scope:                domain.IncidentScopeRegional,
				SubjectKind:          domain.IncidentSubjectAvailability,
				Status:               domain.AlertStatusResolved,
				ResolvedAt:           &hb.Time,
				Reason:               hb.Msg,
				ConfigRevision:       configRevision,
			}
			commit.Alert = &domain.Alert{
				ProbeID:              domain.LocalProbeID,
				AssignmentGeneration: generation,
				MonitorID:            monitor.ID,
				Status:               domain.AlertStatusResolved,
				ResolvedAt:           &hb.Time,
			}
			commit.ThrottleClear = true
		}
		if commit.Incident != nil {
			var channels []int64
			if settings != nil {
				channels = settings.NotificationIDs
				if first := settings.Escalation; first != nil && cur == domain.StatusDown {
					commit.Escalation = &domain.AlertEscalation{
						MonitorID: monitor.ID, PolicyID: first.PolicyID, NextStep: first.StepOrder,
						NextRunAt: hb.Time.UTC().Add(time.Duration(first.WaitMinutes) * time.Minute), Status: domain.EscalationStatePending,
					}
				}
			} else {
				links, err := s.monitorNotifs.ListByMonitor(ctx, monitor.ID)
				if err != nil {
					return nil, nil, fmt.Errorf("read delivery links: %w", err)
				}
				for _, link := range links {
					if link != nil {
						channels = append(channels, link.NotificationID)
					}
				}
			}
			for _, channel := range channels {
				commit.DeliveryIntents = append(commit.DeliveryIntents, domain.DeliveryIntent{
					ProbeID:             domain.LocalProbeID,
					NotificationID:      channel,
					NotificationVersion: configRevision,
					EventKind:           domain.DeliveryEventStatusChange,
					AvailableAt:         hb.Time,
				})
			}
		}
	}
	saved, err := s.regional.CommitLocalHeartbeat(ctx, commit)
	if err != nil {
		return nil, nil, fmt.Errorf("heartbeat service: local commit: %w", err)
	}
	return saved, oldStatus, nil
}

// waitLocalHeartbeatRetry gives concurrent state writers time to finish instead
// of burning the complete-attempt budget in a tight loop. The 15 configured
// delays total at most 575ms (excluding DB work and scheduling) and honor
// caller cancellation.
// Every retry still re-reads state and commits with the original authority.
func waitLocalHeartbeatRetry(ctx context.Context, attempt int) error {
	delay := time.Duration((5<<min(attempt, 3))+rand.IntN(5)) * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// maxCheckMessage is what an incident and a probe can store of a check's message. A longer
// one would be refused together with the whole result, so an outage went unnoticed.
const maxCheckMessage = 4096

// storableResult cleans the texts of a check result that come from the checked system.
func storableResult(result ports.CheckResult) ports.CheckResult {
	result.Message = domain.StorableText(result.Message, maxCheckMessage)
	result.Conditions = slices.Clone(result.Conditions)
	for i := range result.Conditions {
		result.Conditions[i].Message = domain.StorableText(result.Conditions[i].Message, maxConditionMessage)
	}
	return result
}

func (s *HeartbeatService) persistTLSInfo(ctx context.Context, repo ports.TLSInfoRepository, monitorID int64, metadata map[string]string) {
	if metadata == nil {
		return
	}
	daysStr, ok := metadata["tls_days_remaining"]
	if !ok || daysStr == "" {
		return
	}
	days, err := strconv.Atoi(daysStr)
	if err != nil {
		return
	}
	now := time.Now().UTC()

	// Prefer the exact certificate NotAfter instant from the checker. Reconstructing
	// by adding rounded whole days to "now" loses the real wall-clock and breaks
	// renewal detection for certificate-expiry alerts.
	var notAfter time.Time
	if raw, has := metadata["tls_not_after"]; has && raw != "" {
		if t, perr := time.Parse(time.RFC3339, raw); perr == nil {
			notAfter = t.UTC()
		} else if t, perr := time.Parse(time.RFC3339Nano, raw); perr == nil {
			notAfter = t.UTC()
		}
	}
	if notAfter.IsZero() {
		// Legacy metadata without tls_not_after — last-resort reconstruction.
		notAfter = now.AddDate(0, 0, days)
	}

	info := &ports.TLSInfo{
		MonitorID:     monitorID,
		DaysRemaining: days,
		NotAfter:      notAfter,
		Issuer:        metadata["tls_issuer"],
		CheckedAt:     now,
	}

	// Preserve certificate-alert threshold state across ordinary heartbeat
	// upserts. Without this, every check would wipe last_cert_alert_* and
	// CertificateAlertService would re-fire the same threshold forever.
	prev, err := repo.GetByMonitorID(ctx, monitorID)
	if err != nil && !errors.Is(err, ports.ErrNotFound) && !errors.Is(err, domain.ErrNotFound) {
		return // Writing now would erase that state. The next check stores the certificate.
	}
	if err == nil && prev != nil {
		if !prev.LastCertAlertNotAfter.IsZero() && prev.LastCertAlertNotAfter.UTC().Equal(notAfter) {
			info.LastCertAlertThreshold = prev.LastCertAlertThreshold
			info.LastCertAlertNotAfter = prev.LastCertAlertNotAfter
		}
		// Different NotAfter (renewal): leave alert fields zero so the next
		// CertificateAlertService evaluation starts fresh.
	}

	_ = repo.Upsert(ctx, info)
}

// clampLatencyMs converts a check latency (int64 ms) into the domain Heartbeat
// int field without overflowing on 32-bit platforms (or absurd values).
// Negative latencies are treated as "not measured" (0).
func clampLatencyMs(ms int64) int {
	if ms <= 0 {
		return 0
	}
	if ms > math.MaxInt {
		return math.MaxInt
	}
	return int(ms)
}
