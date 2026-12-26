package repository

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// AlertStore implements assignment-scoped alert persistence for both SQL engines.
type AlertStore struct {
	db        *bun.DB
	scope     AuxiliaryScope
	translate func(error) error
}

// NewAlertStore creates the local compatibility view.
func NewAlertStore(db *bun.DB, translate func(error) error) *AlertStore {
	return &AlertStore{db: db, translate: translate}
}

var _ ports.AlertRepository = (*AlertStore)(nil)
var _ ports.AlertAckTokenRotator = (*AlertStore)(nil)
var _ ports.RegionalAlertRepository = (*AlertStore)(nil)
var _ ports.AlertSourceRepository = (*AlertStore)(nil)
var _ ports.AlertInitialNotificationRecorder = (*AlertStore)(nil)

// ForAssignment confines reads and writes to this assignment, including historical IDs.
func (r *AlertStore) ForAssignment(probeID string, generation int64) (ports.AlertRepository, error) {
	scope, err := NewAuxiliaryScope(probeID, generation)
	if err != nil {
		return nil, err
	}
	return &AlertStore{db: r.db, scope: scope, translate: r.translate}, nil
}

func (r *AlertStore) filter(q *bun.SelectQuery) *bun.SelectQuery {
	if r.scope.ProbeID != "" {
		return q.Where("probe_id = ? AND assignment_generation = ?", r.scope.ProbeID, r.scope.Generation)
	}
	return q.Where("probe_id = ?", domain.LocalProbeID)
}

// Create inserts a firing incident without borrowing an earlier generation.
func (r *AlertStore) Create(ctx context.Context, a *domain.Alert) error {
	if a == nil || a.MonitorID < 1 {
		return domain.ErrValidation
	}
	scope, err := r.scope.Resolve(ctx, r.db, a.MonitorID)
	if err != nil {
		return r.translate(err)
	}
	if (a.ProbeID != "" && a.ProbeID != scope.ProbeID) ||
		(a.AssignmentGeneration != 0 && a.AssignmentGeneration != scope.Generation) {
		return domain.ErrValidation
	}
	if a.Status != domain.AlertStatusFiring || a.OpenMonitorID == nil || *a.OpenMonitorID != a.MonitorID || a.AckToken == "" {
		return domain.ErrValidation
	}
	m := AlertModelFromDomain(a)
	if a.TransitionVersion != 0 && a.TransitionVersion != 1 {
		return domain.ErrValidation
	}
	if m.SourceAlertID == "" {
		id, err := uuid.NewRandom()
		if err != nil {
			return fmt.Errorf("alert source identity: %w", err)
		}
		m.SourceAlertID = id.String()
	} else {
		m.SourceAlertID, err = canonicalIdentity("source_alert_id", m.SourceAlertID)
		if err != nil {
			return err
		}
	}
	m.TransitionVersion = 1
	m.ProbeID, m.AssignmentGeneration = scope.ProbeID, scope.Generation
	now := time.Now().UTC()
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = now
	}
	if m.FiredAt.IsZero() {
		m.FiredAt = now
	}
	maxAckTokenExpiry := now.Add(domain.AlertAckTokenLifetime)
	if m.AckTokenExpiresAt.IsZero() || m.AckTokenExpiresAt.After(maxAckTokenExpiry) {
		m.AckTokenExpiresAt = maxAckTokenExpiry
	}
	normalizeAlertTimes(m)
	if _, err := r.db.NewInsert().Model(m).Exec(ctx); err != nil {
		return r.translate(err)
	}
	*a = *m.ToDomain()
	return nil
}

// Update changes lifecycle state only. Identity, token and outage start are immutable.
// Conditional writes prevent a delayed acknowledgement from reopening a resolved incident.
func (r *AlertStore) Update(ctx context.Context, a *domain.Alert) error {
	if a == nil || a.ID < 1 {
		return domain.ErrValidation
	}
	m := AlertModelFromDomain(a)
	if m.ProbeID == "" {
		m.ProbeID = domain.LocalProbeID
	}
	if m.AssignmentGeneration == 0 {
		m.AssignmentGeneration = 1
	}
	if r.scope.ProbeID != "" {
		if m.ProbeID != r.scope.ProbeID || m.AssignmentGeneration != r.scope.Generation {
			return ports.ErrNotFound
		}
	} else if m.ProbeID != domain.LocalProbeID {
		return ports.ErrNotFound
	}
	m.UpdatedAt = time.Now().UTC()
	normalizeAlertTimes(m)

	// Alerts of the incident may be going out right now. The checks before a send lock the
	// same rows in another order, so this can meet a deadlock.
	return runAuthorityTx(ctx, r.db, nil, func(ctx context.Context, tx bun.Tx) error {
		q := tx.NewUpdate().Model(m).WherePK().
			Where("monitor_id = ? AND probe_id = ? AND assignment_generation = ?", m.MonitorID, m.ProbeID, m.AssignmentGeneration).
			Where("transition_version < ?", int64(math.MaxInt64))
		switch m.Status {
		case domain.AlertStatusAcked:
			if m.AckedAt == nil || m.OpenMonitorID == nil || *m.OpenMonitorID != m.MonitorID {
				return domain.ErrValidation
			}
			q = q.Set("status = ?", m.Status).Set("acked_at = ?", m.AckedAt).
				Set("acked_by_user_id = ?", m.AckedByUserID).Where("status = ?", domain.AlertStatusFiring)
		case domain.AlertStatusResolved:
			if m.ResolvedAt == nil || m.OpenMonitorID != nil {
				return domain.ErrValidation
			}
			q = q.Set("status = ?", m.Status).Set("resolved_at = ?", m.ResolvedAt).Set("open_monitor_id = NULL").
				Where("status IN (?, ?)", domain.AlertStatusFiring, domain.AlertStatusAcked)
		default:
			return domain.ErrValidation
		}
		res, err := q.Set("transition_version = transition_version + 1").Set("updated_at = ?", m.UpdatedAt).Exec(ctx)
		if err != nil {
			return r.translate(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("alert update affected rows: %w", err)
		}
		stored := new(AlertModel)
		filterQuery := tx.NewSelect().Model(stored)
		if tx.Dialect().Name() == dialect.MySQL {
			// A plain read takes a snapshot. Any result of a send that is stored after it
			// would end this transaction below (Error 1020).
			filterQuery = filterQuery.For("UPDATE")
		}
		if r.scope.ProbeID != "" {
			filterQuery = filterQuery.Where("probe_id = ? AND assignment_generation = ?", r.scope.ProbeID, r.scope.Generation)
		} else {
			filterQuery = filterQuery.Where("probe_id = ?", domain.LocalProbeID)
		}
		if err := filterQuery.Where("id = ?", a.ID).Scan(ctx); err != nil {
			return r.translate(err)
		}
		normalizeAlertTimes(stored)
		if stored.MonitorID != m.MonitorID || stored.ProbeID != m.ProbeID || stored.AssignmentGeneration != m.AssignmentGeneration {
			return ports.ErrNotFound
		}
		if n == 0 && stored.Status != m.Status {
			return ports.ErrConflict
		}

		if n > 0 && stored.SourceAlertID != "" {
			incUpdate := tx.NewUpdate().TableExpr("probe_incidents").
				Set("status = ?", m.Status).
				Set("transition_version = ?", stored.TransitionVersion).
				Set("updated_at = ?", m.UpdatedAt).
				Where("source_alert_id = ?", stored.SourceAlertID)
			if m.Status == domain.AlertStatusAcked {
				incUpdate = incUpdate.Set("acked_at = ?", m.AckedAt)
			} else if m.Status == domain.AlertStatusResolved {
				incUpdate = incUpdate.Set("resolved_at = ?", m.ResolvedAt)
			}
			if _, err := incUpdate.Exec(ctx); err != nil {
				return r.translate(err)
			}

			if m.Status == domain.AlertStatusAcked {
				if _, err := tx.NewUpdate().TableExpr("probe_delivery_intents").
					Set("status = ?", domain.DeliveryStatusSuperseded).
					Set("outcome_at = ?", m.UpdatedAt).
					Where("source_alert_id = ? AND status IN (?, ?)", stored.SourceAlertID, domain.DeliveryStatusPending, domain.DeliveryStatusRetrying).
					Exec(ctx); err != nil {
					return r.translate(err)
				}
			} else if m.Status == domain.AlertStatusResolved {
				if _, err := tx.NewUpdate().TableExpr("probe_delivery_intents").
					Set("status = ?", domain.DeliveryStatusSuperseded).
					Set("outcome_at = ?", m.UpdatedAt).
					Where("source_alert_id = ? AND status IN (?, ?)", stored.SourceAlertID, domain.DeliveryStatusPending, domain.DeliveryStatusRetrying).
					Exec(ctx); err != nil {
					return r.translate(err)
				}
				if _, err := tx.NewDelete().TableExpr("notification_throttles").
					Where("monitor_id = ? AND probe_id = ? AND assignment_generation = ?", m.MonitorID, m.ProbeID, m.AssignmentGeneration).
					Exec(ctx); err != nil {
					return r.translate(err)
				}
			}
		}

		*a = *stored.ToDomain()
		return nil
	})
}

// GetBySourceAlertID resolves the stable source identity within this view's scope.
// Knowing an identity grants no authorization and cannot use the token ack path.
func (r *AlertStore) GetBySourceAlertID(ctx context.Context, sourceAlertID string) (*domain.Alert, error) {
	id, err := canonicalIdentity("source_alert_id", sourceAlertID)
	if err != nil {
		return nil, err
	}
	m := new(AlertModel)
	if err := r.filter(r.db.NewSelect().Model(m)).Where("source_alert_id = ?", id).Scan(ctx); err != nil {
		return nil, r.translate(err)
	}
	normalizeAlertTimes(m)
	return m.ToDomain(), nil
}

// GetByID reads one incident within this repository's scope.
func (r *AlertStore) GetByID(ctx context.Context, id int64) (*domain.Alert, error) {
	m := new(AlertModel)
	if err := r.filter(r.db.NewSelect().Model(m)).Where("id = ?", id).Scan(ctx); err != nil {
		return nil, r.translate(err)
	}
	normalizeAlertTimes(m)
	return m.ToDomain(), nil
}

// GetByAckToken reads a local deep-link token. Remote links are not supported.
func (r *AlertStore) GetByAckToken(ctx context.Context, token string) (*domain.Alert, error) {
	m := new(AlertModel)
	if err := r.filter(r.db.NewSelect().Model(m)).Where("probe_id = ?", domain.LocalProbeID).
		Where("ack_token = ?", token).Scan(ctx); err != nil {
		return nil, r.translate(err)
	}
	normalizeAlertTimes(m)
	return m.ToDomain(), nil
}

// RotateAckToken atomically replaces a firing alert's current public token.
func (r *AlertStore) RotateAckToken(ctx context.Context, alertID int64, expectedToken, newToken string, issuedAt time.Time) (*domain.Alert, error) {
	if alertID < 1 || expectedToken == "" || newToken == "" || issuedAt.IsZero() {
		return nil, domain.ErrValidation
	}
	issuedAt = issuedAt.UTC()
	q := r.db.NewUpdate().TableExpr("alerts").
		Set("ack_token = ?", newToken).
		Set("ack_token_expires_at = ?", issuedAt.Add(domain.AlertAckTokenLifetime)).
		Set("updated_at = ?", issuedAt).
		Where("id = ? AND ack_token = ? AND status = ?", alertID, expectedToken, domain.AlertStatusFiring)
	if r.scope.ProbeID != "" {
		q = q.Where("probe_id = ? AND assignment_generation = ?", r.scope.ProbeID, r.scope.Generation)
	} else {
		q = q.Where("probe_id = ?", domain.LocalProbeID)
	}
	res, err := q.Exec(ctx)
	if err != nil {
		return nil, r.translate(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("alert token rotation affected rows: %w", err)
	}
	if n != 1 {
		return nil, ports.ErrConflict
	}
	return r.GetByID(ctx, alertID)
}

// GetOpenByMonitorID reads the bound assignment, or the current local assignment.
func (r *AlertStore) GetOpenByMonitorID(ctx context.Context, monitorID int64) (*domain.Alert, error) {
	m := new(AlertModel)
	q := r.scope.Filter(r.db.NewSelect().Model(m), "alert_model").Where("open_monitor_id = ?", monitorID)
	if err := q.Scan(ctx); err != nil {
		return nil, r.translate(err)
	}
	normalizeAlertTimes(m)
	return m.ToDomain(), nil
}

// List returns scoped history with deterministic newest-first order.
func (r *AlertStore) List(ctx context.Context, filter ports.AlertFilter) ([]*domain.Alert, error) {
	var models []*AlertModel
	q := r.filter(r.db.NewSelect().Model(&models))
	if filter.RestrictToMonitorIDs {
		if len(filter.MonitorIDs) == 0 {
			return []*domain.Alert{}, nil
		}
		q = q.Where("monitor_id IN (?)", bun.List(filter.MonitorIDs))
	}
	if filter.MonitorID != nil {
		q = q.Where("monitor_id = ?", *filter.MonitorID)
	}
	if filter.OpenOnly {
		q = q.Where("status IN (?, ?)", domain.AlertStatusFiring, domain.AlertStatusAcked)
	} else if len(filter.Statuses) > 0 {
		q = q.Where("status IN (?)", bun.List(filter.Statuses))
	}
	if filter.Limit > 0 {
		q = q.Limit(int64(filter.Limit))
	}
	if filter.Offset > 0 {
		q = q.Offset(int64(filter.Offset))
	}
	if err := q.Order("fired_at DESC", "id DESC").Scan(ctx); err != nil {
		return nil, r.translate(err)
	}
	out := make([]*domain.Alert, len(models))
	for i, m := range models {
		normalizeAlertTimes(m)
		out[i] = m.ToDomain()
	}
	return out, nil
}

func normalizeAlertTimes(m *AlertModel) {
	m.FiredAt, m.AckTokenExpiresAt, m.CreatedAt, m.UpdatedAt = m.FiredAt.UTC(), m.AckTokenExpiresAt.UTC(), m.CreatedAt.UTC(), m.UpdatedAt.UTC()
	if m.AckedAt != nil {
		at := m.AckedAt.UTC()
		m.AckedAt = &at
	}
	if m.ResolvedAt != nil {
		at := m.ResolvedAt.UTC()
		m.ResolvedAt = &at
	}
}

// MarkInitialNotified records the first step-zero attempt for an alert in this
// view's scope. A second mark is a no-op, so the earliest attempt is kept.
func (r *AlertStore) MarkInitialNotified(ctx context.Context, alertID int64, at time.Time) error {
	if alertID < 1 {
		return domain.ErrValidation
	}
	q := r.db.NewUpdate().TableExpr("alerts").
		Set("initial_notified_at = ?", at.UTC()).
		Where("id = ?", alertID).
		Where("initial_notified_at IS NULL")
	if r.scope.ProbeID != "" {
		q = q.Where("probe_id = ? AND assignment_generation = ?", r.scope.ProbeID, r.scope.Generation)
	} else {
		q = q.Where("probe_id = ?", domain.LocalProbeID)
	}
	if _, err := q.Exec(ctx); err != nil {
		return r.translate(err)
	}
	return nil
}
