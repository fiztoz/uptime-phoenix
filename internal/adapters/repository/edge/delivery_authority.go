package edge

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

var _ ports.EdgeDeliveryRepository = (*Store)(nil)

// edgeMaxProviderBudget bounds one authorization plus provider send.
const edgeMaxProviderBudget = 30 * time.Second

// AuthorizeEdgeDelivery serializes the final lifecycle read against ACK and
// source recording. The returned item comes from storage, not the caller.
func (s *Store) AuthorizeEdgeDelivery(ctx context.Context, claim domain.DeliveryClaim, config domain.ProbeConfigMetadata, budget time.Duration) (*domain.QueuedDelivery, error) {
	if !domain.ValidHubID(claim.DeliveryID) || claim.Attempt < 1 || claim.LeaseToken == "" || !domain.ValidProbeConfigMetadata(config) || claim.ProbeID != config.ProbeID || budget <= 0 || budget > edgeMaxProviderBudget {
		return nil, domain.ErrValidation
	}
	var out *domain.QueuedDelivery
	err := s.write(ctx, func(ctx context.Context, tx bun.Tx, identity domain.EdgeIdentity) error {
		if identity.ProbeID != claim.ProbeID || identity.HubID != config.HubID {
			return ports.ErrConflict
		}
		active, err := readActiveConfig(ctx, tx)
		if err != nil {
			return err
		}
		if !domain.SameProbeConfigMetadata(active.Snapshot.ProbeConfigMetadata, config) {
			return ports.ErrStaleLocalState
		}
		var row edgeDeliveryRow
		if err := tx.NewSelect().Model(&row).Where("delivery_id = ?", claim.DeliveryID).Scan(ctx); err != nil {
			return err
		}
		item := row.queued(identity.ProbeID, identity.StreamID)
		if item.Status != domain.DeliveryStatusLeased || item.Attempt != claim.Attempt || item.LeaseToken != claim.LeaseToken {
			return ports.ErrConflict
		}
		// Use database time for the authority check, including its millisecond
		// precision. Source observation time never extends a provider lease.
		var timestamp string
		if err := tx.NewRaw("SELECT strftime('%Y-%m-%d %H:%M:%f','now')").Scan(ctx, &timestamp); err != nil {
			return err
		}
		now, err := time.ParseInLocation("2006-01-02 15:04:05.999999", timestamp, time.UTC)
		if err != nil {
			return err
		}
		if item.LeasedAt == nil || now.Before(item.LeasedAt.UTC().Truncate(time.Millisecond)) || item.LeaseUntil == nil || !now.Add(budget).Before(*item.LeaseUntil) {
			return ports.ErrConflict
		}
		var rowIncident edgeIncidentRow
		if err := tx.NewSelect().Model(&rowIncident).Where("source_alert_id = ?", item.SourceAlertID).Scan(ctx); err != nil {
			return err
		}
		inc := rowIncident.incident(identity.ProbeID)
		if inc.Scope != domain.IncidentScopeRegional || inc.MonitorID != item.MonitorID || inc.AssignmentGeneration != item.AssignmentGeneration ||
			inc.TransitionVersion < item.SourceTransitionVersion || !inc.StartedAt.Equal(item.StartedAt) {
			return nil
		}
		// Escalation advances a firing availability incident without retiring its
		// earlier DOWN work. Other subjects and recovery snapshots still require
		// the exact transition; their contents may have been superseded.
		if inc.TransitionVersion != item.SourceTransitionVersion &&
			(inc.SubjectKind != domain.IncidentSubjectAvailability || item.CheckStatus != domain.StatusDown) {
			return nil
		}
		if item.EventKind == domain.DeliveryEventCertificateExpiry {
			// A certificate intent is authorized by its own incident identity, not by
			// the availability lifecycle: the threshold and exact expiry must still be
			// the ones this snapshot was committed for, and the incident must still be
			// open. A retired or advanced incident makes the work obsolete.
			content := item.Certificate
			if inc.SubjectKind != domain.IncidentSubjectCertificate || !domain.ValidEdgeCertAlertContent(content) ||
				content.Threshold != int(inc.CertificateThreshold) || inc.CertificateNotAfter == nil ||
				!content.NotAfter.UTC().Equal(inc.CertificateNotAfter.UTC()) || inc.Status != domain.AlertStatusFiring {
				return nil
			}
			out = &item
			return nil
		}
		if item.EventKind == domain.DeliveryEventCapacityCondition {
			// A capacity intent is authorized by its capacity incident: the condition
			// kind must still be the one this snapshot was committed for. A restate
			// supersedes pages for older states instead of sending them late.
			content := item.Condition
			if inc.SubjectKind != domain.IncidentSubjectCapacity || !domain.ValidEdgeConditionAlertContent(content) ||
				content.Kind != inc.ConditionKind || inc.Status != domain.AlertStatusFiring && inc.Status != domain.AlertStatusResolved {
				return nil
			}
			if inc.Status == domain.AlertStatusFiring && item.IncidentStatus != domain.AlertStatusFiring ||
				inc.Status == domain.AlertStatusResolved && item.IncidentStatus != domain.AlertStatusResolved {
				return nil
			}
			out = &item
			return nil
		}
		if inc.SubjectKind != domain.IncidentSubjectAvailability || item.Certificate != nil || item.Condition != nil {
			return nil
		}
		if err := requireRegionalApplication(ctx, tx, identity, item.MonitorID, item.AssignmentGeneration, config.Revision); err != nil {
			return err
		}
		switch item.CheckStatus {
		case domain.StatusDown:
			if inc.Status != domain.AlertStatusFiring || inc.AckedAt != nil {
				return nil
			}
		case domain.StatusUp:
			if inc.Status != domain.AlertStatusResolved || inc.ResolvedAt == nil || item.ResolvedAt == nil || !inc.ResolvedAt.Equal(*item.ResolvedAt) {
				return nil
			}
			// A message that the monitor is up is wrong once it is down again. A summary
			// says when it was down, and it is the only notice of that outage.
			if item.EventKind != domain.DeliveryEventIncidentSummary {
				downAgain, err := tx.NewSelect().Model((*edgeIncidentRow)(nil)).
					Where("monitor_id = ? AND generation = ? AND subject_kind = ?", item.MonitorID, item.AssignmentGeneration, domain.IncidentSubjectAvailability).
					Where("status IN (?, ?) AND source_alert_id <> ?", domain.AlertStatusFiring, domain.AlertStatusAcked, item.SourceAlertID).Exists(ctx)
				if err != nil || (downAgain && item.SourceAlertID == "") {
					return err
				}
			}
		default:
			return nil
		}
		// A live aggregate source hold blocks new regional availability provider
		// starts; the ordinary worker records the superseded outcome. A both-mode
		// hold retains regional work. The certificate/capacity branches above keep
		// independent scopes: they never consult the gate or journal a grant.
		held, err := aggregateSourceHoldActive(ctx, tx, item.MonitorID)
		if err != nil {
			return err
		}
		if held {
			return nil
		}
		// One opaque grant covers authorization plus provider I/O for this claim.
		// Its exact release is journaled only after the provider call returns.
		grant, err := insertProviderAttempt(ctx, tx, item.DeliveryID, item.Attempt, item.MonitorID, now)
		if err != nil {
			return err
		}
		item.ProviderAttemptID = grant
		out = &item
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
