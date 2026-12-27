package services

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// Fixed certificate-expiry thresholds (days). Not user-configurable in Sprint C.
var certExpiryThresholds = []int{30, 14, 7}

// certAlertNotifier dispatches a pre-built certificate AlertContext to the
// monitor's attached providers. Satisfied by *NotificationService.
type certAlertNotifier interface {
	DispatchTracked(ctx context.Context, monitor *domain.Monitor, alert domain.AlertContext) (bool, error)
}

// unsentCertAlert is an alert that no channel accepted.
type unsentCertAlert struct {
	threshold int
	notAfter  time.Time
	failures  int64
	after     time.Time    // no other try before this time
	retry     func() error // set while the alert is in line for another try
}

// certObserver is a monitor together with the probe that checks it.
type certObserver struct {
	monitorID int64
	probeID   string
}

// sentCertAlert is the last alert that a channel accepted.
type sentCertAlert struct {
	generation int64
	threshold  int
	notAfter   time.Time
}

// CertificateAlertService evaluates HTTPS check metadata and fires once-per-
// threshold certificate-expiry alerts. It runs in the owning heartbeat worker
// (called from HeartbeatService.Record), never as an EventBus subscriber, so
// Redis fan-out cannot duplicate alerts under split mode.
//
// Alert state (last threshold + certificate NotAfter) is persisted inside
// TLSInfo so a worker restart does not re-send the same threshold.
type CertificateAlertService struct {
	tlsInfo     ports.TLSInfoRepository
	notifier    certAlertNotifier
	maintenance maintenanceChecker
	now         func() time.Time

	mu       sync.Mutex
	sending  map[int64]bool             // monitors whose alert is being sent
	unsent   map[int64]*unsentCertAlert // by monitor
	sent     map[certObserver]sentCertAlert
	retrying bool // retryUnsent is running
}

// NewCertificateAlertService creates a certificate-expiry alert evaluator.
func NewCertificateAlertService(
	tlsInfo ports.TLSInfoRepository,
	notifier certAlertNotifier,
	maintenance maintenanceChecker,
) *CertificateAlertService {
	return &CertificateAlertService{
		tlsInfo:     tlsInfo,
		notifier:    notifier,
		maintenance: maintenance,
		now:         time.Now,
		sending:     map[int64]bool{},
		unsent:      map[int64]*unsentCertAlert{},
		sent:        map[certObserver]sentCertAlert{},
	}
}

// begin reports whether the check has to send the alert itself, which it does for the
// first try. A later try gets in line. Overlapping checks must not send an alert twice.
func (s *CertificateAlertService) begin(monitorID int64, threshold int, notAfter time.Time, send func() error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sending[monitorID] {
		return false
	}
	alert := s.unsent[monitorID]
	if alert == nil || alert.threshold != threshold || !alert.notAfter.Equal(notAfter) {
		delete(s.unsent, monitorID)
		s.sending[monitorID] = true
		return true
	}
	if !s.now().Before(alert.after) {
		alert.retry = send
		if !s.retrying {
			s.retrying = true
			go s.retryUnsent()
		}
	}
	return false
}

func (s *CertificateAlertService) end(monitorID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sending, monitorID)
}

// tried stores the outcome of a try. A failed alert is tried again by the next check,
// then after growing waits.
func (s *CertificateAlertService) tried(monitorID int64, threshold int, notAfter time.Time, failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !failed {
		delete(s.unsent, monitorID)
		return
	}
	alert := s.unsent[monitorID]
	if alert == nil {
		alert = &unsentCertAlert{threshold: threshold, notAfter: notAfter}
		s.unsent[monitorID] = alert
	}
	alert.after = s.now()
	if alert.failures++; alert.failures > 1 {
		alert.after = alert.after.Add(CalculateBackoff(alert.failures - 1))
	}
}

// sentThreshold returns the threshold that this process sent for a certificate, or zero.
func (s *CertificateAlertService) sentThreshold(observer certObserver, generation int64, notAfter time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	sent, ok := s.sent[observer]
	if !ok || sent.generation != generation || !sent.notAfter.Equal(notAfter) {
		return 0
	}
	return sent.threshold
}

// retryUnsent works through the alerts in line, one at a time. It does not run inside
// a check: the hub runs only a few checks at once, and a channel that hangs takes 10
// seconds for every alert.
func (s *CertificateAlertService) retryUnsent() {
	for {
		monitorID, retry := s.nextRetry()
		if retry == nil {
			return
		}
		func() {
			defer s.end(monitorID)
			defer func() {
				if p := recover(); p != nil {
					slog.Error("certificate alert: panic in a retry", "monitor_id", monitorID, "panic", fmt.Sprint(p))
				}
			}()
			_ = retry() // It logs its errors.
		}()
	}
}

// nextRetry takes the alert that has waited longest, so that alerts for a broken
// channel cannot keep others waiting for ever.
func (s *CertificateAlertService) nextRetry() (int64, func() error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var next int64
	for monitorID, alert := range s.unsent {
		if alert.retry != nil && (next == 0 || alert.after.Before(s.unsent[next].after)) {
			next = monitorID
		}
	}
	if next == 0 {
		s.retrying = false
		return 0, nil
	}
	retry := s.unsent[next].retry
	s.unsent[next].retry = nil
	s.sending[next] = true
	return next, retry
}

// leaveLine takes back a try that has not begun.
func (s *CertificateAlertService) leaveLine(monitorID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if alert := s.unsent[monitorID]; alert != nil {
		alert.retry = nil
	}
}

// OnCheck evaluates TLS metadata from a check result and may dispatch a
// certificate-expiry alert. Failures are logged; they never fail the heartbeat.
//
// Lifecycle (handoff §3.5):
//   - opt-in via monitor.CertExpiryNotify
//   - exact NotAfter from metadata (never reconstruct from rounded days)
//   - thresholds 30/14/7; alert the most urgent applicable once
//   - persist last sent threshold + NotAfter; renewal resets
//   - a threshold that no channel accepted is not sent yet: later checks try again
//   - maintenance suppresses send AND does not mark threshold sent
//   - only notifications attached to the monitor are used
func (s *CertificateAlertService) OnCheck(ctx context.Context, monitor *domain.Monitor, metadata map[string]string) {
	if s == nil {
		return
	}
	if err := s.onCheck(ctx, s.tlsInfo, monitor, metadata, domain.LocalProbeID, 0); err != nil {
		slog.Error("certificate alert: evaluation failed", "error", err)
	}
}

// OnAssignmentCheck evaluates certificate thresholds for a trusted owning
// assignment. Hub replay must only persist evidence, never call this method.
func (s *CertificateAlertService) OnAssignmentCheck(ctx context.Context, monitor *domain.Monitor, probeID string, generation int64, metadata map[string]string) error {
	if s == nil || monitor == nil || monitor.ID <= 0 {
		return fmt.Errorf("missing certificate evaluator or monitor: %w", domain.ErrValidation)
	}
	factory, ok := s.tlsInfo.(ports.RegionalTLSInfoRepository)
	if !ok {
		return fmt.Errorf("TLS repository does not support assignments: %w", domain.ErrValidation)
	}
	repo, err := factory.ForAssignment(probeID, generation)
	if err != nil {
		return err
	}
	return s.onCheck(ctx, repo, monitor, metadata, probeID, generation)
}

func (s *CertificateAlertService) onCheck(ctx context.Context, repo ports.TLSInfoRepository, monitor *domain.Monitor, metadata map[string]string, probeID string, generation int64) error {
	if s == nil || monitor == nil {
		return nil
	}
	s.leaveLine(monitor.ID) // Every check decides anew whether an alert is due.
	if !monitor.CertExpiryNotify {
		return nil
	}
	if repo == nil || s.notifier == nil {
		return nil
	}
	if metadata == nil {
		return nil
	}

	notAfter, days, issuer, ok := parseCertMetadata(metadata, s.now())
	if !ok {
		return nil
	}

	threshold, has := mostUrgentThreshold(days)
	if !has {
		// Still refresh the cached TLS row's non-alert fields via HeartbeatService;
		// no alert work needed above 30 days.
		return nil
	}

	alert := domain.AlertContext{
		AlertScope:           domain.AlertScopeMonitor,
		DeliveryScope:        domain.IncidentScopeRegional,
		ProbeID:              probeID,
		AssignmentGeneration: generation,
		MonitorID:            monitor.ID,
		MonitorName:          monitor.Name,
		MonitorType:          monitor.Type,
		MonitorTarget:        monitor.Target(),
		MonitorDescription:   monitor.Description,
		MonitorOwner:         monitor.Owner,
		EventKind:            domain.AlertEventCertificateExpiry,
		Message:              formatCertExpiryMessage(monitor.Name, threshold, days, issuer, notAfter),
		CertThreshold:        threshold,
		CertDaysRemaining:    days,
		CertIssuer:           issuer,
		CertNotAfter:         &notAfter,
		StartedAt:            s.now().UTC(),
	}

	send := func() error { return s.send(context.WithoutCancel(ctx), repo, monitor, alert) }
	if !s.begin(monitor.ID, threshold, notAfter, send) {
		return nil
	}
	defer s.end(monitor.ID)
	return send()
}

// send dispatches the alert unless it was sent already, and stores that it was sent.
func (s *CertificateAlertService) send(ctx context.Context, repo ports.TLSInfoRepository, monitor *domain.Monitor, alert domain.AlertContext) error {
	threshold, days, issuer, notAfter := alert.CertThreshold, alert.CertDaysRemaining, alert.CertIssuer, *alert.CertNotAfter

	// Maintenance: do not send and do not mark the threshold as sent.
	if s.maintenance != nil {
		if active, err := s.maintenance.IsActive(ctx, monitor.ID); err != nil {
			slog.Warn("certificate alert: maintenance check failed, continuing",
				"monitor_id", monitor.ID, "error", err)
		} else if active {
			return nil
		}
	}

	existing, err := repo.GetByMonitorID(ctx, monitor.ID)
	if err != nil && err != ports.ErrNotFound && err != domain.ErrNotFound {
		slog.Warn("certificate alert: load TLS info failed",
			"monitor_id", monitor.ID, "error", err)
		// Fall through with empty prior state rather than drop the alert entirely.
		existing = nil
	} else if err != nil {
		existing = nil
	}

	lastThreshold := 0
	if existing != nil {
		// Renewal: a different NotAfter resets threshold state.
		if !existing.LastCertAlertNotAfter.IsZero() &&
			!existing.LastCertAlertNotAfter.UTC().Equal(notAfter.UTC()) {
			lastThreshold = 0
		} else {
			lastThreshold = existing.LastCertAlertThreshold
		}
	}

	// The stored threshold can be missing although the alert was sent: the write failed, or
	// a check that ran at the same time stored the certificate as it was before the alert.
	observer := certObserver{monitorID: monitor.ID, probeID: alert.ProbeID}
	unstored := s.sentThreshold(observer, alert.AssignmentGeneration, notAfter)
	if lastThreshold > 0 && unstored >= lastThreshold {
		unstored = 0
	} else if unstored > 0 {
		lastThreshold = unstored
	}

	store := func(threshold int) error {
		info := &ports.TLSInfo{
			MonitorID:              monitor.ID,
			DaysRemaining:          days,
			NotAfter:               notAfter,
			Issuer:                 issuer,
			CheckedAt:              s.now().UTC(),
			LastCertAlertThreshold: threshold,
			LastCertAlertNotAfter:  notAfter,
		}
		// Preserve prior issuer/days if we somehow lost them (should not happen).
		if existing != nil && info.Issuer == "" {
			info.Issuer = existing.Issuer
		}
		if err := repo.Upsert(ctx, info); err != nil {
			return fmt.Errorf("persist certificate threshold: %w", err)
		}
		return nil
	}
	// Already sent this threshold (or a more urgent one) for this certificate.
	// More urgent = smaller threshold number. Sending 7 covers 14/30 for this cert.
	if lastThreshold > 0 && threshold >= lastThreshold {
		if unstored > 0 {
			return store(unstored)
		}
		return nil
	}

	delivered, err := s.notifier.DispatchTracked(ctx, monitor, alert)
	if err != nil {
		slog.Error("certificate alert: dispatch failed",
			"monitor_id", monitor.ID, "threshold", threshold, "error", err)
	}
	s.tried(monitor.ID, threshold, notAfter, !delivered && err != nil)
	if !delivered {
		// Do not mark sent — a later check can retry the same threshold.
		if err == nil {
			return nil
		}
		return fmt.Errorf("dispatch certificate alert: %w", err)
	}

	s.mu.Lock()
	s.sent[observer] = sentCertAlert{generation: alert.AssignmentGeneration, threshold: threshold, notAfter: notAfter}
	s.mu.Unlock()

	// Persist threshold state on top of the current cert metadata.
	if err := store(threshold); err != nil {
		// Alert already went out; log so operators can inspect. The next check stores the
		// state again. A restart before that may re-send once — acceptable vs losing the
		// alert on a write failure.
		slog.Error("certificate alert: persist threshold state failed",
			"monitor_id", monitor.ID, "threshold", threshold, "error", err)
		return err
	}
	return nil
}

// mostUrgentThreshold returns the tightest threshold that daysRemaining has
// entered. days=20 → 30; days=13 → 14; days=5 → 7; days=45 → none.
func mostUrgentThreshold(daysRemaining int) (int, bool) {
	// Walk from most urgent to least so the first hit is the right one.
	for _, t := range []int{7, 14, 30} {
		if daysRemaining <= t {
			return t, true
		}
	}
	return 0, false
}

func parseCertMetadata(metadata map[string]string, now time.Time) (notAfter time.Time, days int, issuer string, ok bool) {
	issuer = domain.StorableText(metadata["tls_issuer"], 0)

	// Prefer exact NotAfter. Never reconstruct by adding rounded days to now
	// when the checker provides the real instant.
	if raw, has := metadata["tls_not_after"]; has && raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			// Try RFC3339Nano as a fallback.
			t, err = time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				return time.Time{}, 0, "", false
			}
		}
		notAfter = t.UTC()
	} else {
		return time.Time{}, 0, "", false
	}

	if daysStr, has := metadata["tls_days_remaining"]; has && daysStr != "" {
		d, err := strconv.Atoi(daysStr)
		if err != nil {
			// Derive whole days from NotAfter if the days field is corrupt.
			d = int(notAfter.Sub(now.UTC()).Hours() / 24)
			if d < 0 {
				d = 0
			}
		}
		days = d
	} else {
		d := int(notAfter.Sub(now.UTC()).Hours() / 24)
		if d < 0 {
			d = 0
		}
		days = d
	}
	return notAfter, days, issuer, true
}

func formatCertExpiryMessage(name string, threshold, days int, issuer string, notAfter time.Time) string {
	msg := fmt.Sprintf(
		"TLS certificate for %s expires in %d day(s) (threshold: %d days, not after %s)",
		name, days, threshold, notAfter.UTC().Format(time.RFC3339),
	)
	if issuer != "" {
		msg += fmt.Sprintf("; issuer: %s", issuer)
	}
	return msg
}

// Ensure unused threshold table is referenced for documentation/tests.
var _ = certExpiryThresholds
