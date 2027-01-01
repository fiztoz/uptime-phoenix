package repository

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type deliveryIntentModel struct {
	bun.BaseModel           `bun:"table:probe_delivery_intents,alias:intent"`
	DeliveryID              string     `bun:"delivery_id,pk"`
	SourceAlertID           string     `bun:"source_alert_id"`
	SourceTransitionVersion int64      `bun:"source_transition_version"`
	ProbeID                 string     `bun:"probe_id"`
	NotificationID          int64      `bun:"notification_id"`
	NotificationVersion     int64      `bun:"notification_version"`
	EventKind               string     `bun:"event_kind"`
	EscalationPolicyID      int64      `bun:"escalation_policy_id"`
	EscalationStep          int        `bun:"escalation_step"`
	MonitorID               int64      `bun:"monitor_id,nullzero"`
	AssignmentGeneration    int64      `bun:"assignment_generation,nullzero"`
	StreamID                string     `bun:"stream_id,nullzero"`
	SourceSeq               int64      `bun:"source_seq"`
	ConfigRevision          int64      `bun:"config_revision"`
	CheckStatus             int        `bun:"check_status"`
	CheckOutput             string     `bun:"check_output"`
	ObservedAt              time.Time  `bun:"observed_at"`
	IncidentStatus          string     `bun:"incident_status"`
	StartedAt               time.Time  `bun:"started_at"`
	ResolvedAt              *time.Time `bun:"resolved_at"`
	AvailableAt             time.Time  `bun:"available_at"`
	Status                  string     `bun:"status"`
	Attempt                 int64      `bun:"attempt"`
	LeaseToken              *string    `bun:"lease_token"`
	LeasedAt                *time.Time `bun:"leased_at"`
	LeaseUntil              *time.Time `bun:"lease_until"`
	ErrorCode               *string    `bun:"error_code"`
	OutcomeAt               *time.Time `bun:"outcome_at"`
	CreatedAt               time.Time  `bun:"created_at"`
}

var _ ports.LocalDeliveryQueue = (*RegionalCommitStore)(nil)

func copyCommitIncident(incident *domain.RegionalIncident) *domain.RegionalIncident {
	if incident == nil {
		return nil
	}
	copy := *incident
	return &copy
}

func copyCommitAlert(alert *domain.Alert) *domain.Alert {
	if alert == nil {
		return nil
	}
	copy := *alert
	return &copy
}

func copyCommitEscalation(escalation *domain.AlertEscalation) *domain.AlertEscalation {
	if escalation == nil {
		return nil
	}
	copy := *escalation
	return &copy
}

func generateAckToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func commitLifecycleAndDeliveriesTx(ctx context.Context, tx bun.Tx, obs domain.RegionalObservation, commit *domain.LocalHeartbeatCommit) error {
	// Resolve the incident identity before allocating a new UUID. Maintenance and
	// retries do not close an outage, and an acknowledgement must survive either.
	existingOpen, neverTold := false, false
	if commit.Incident != nil && commit.Incident.SourceAlertID == "" {
		open := new(AlertModel)
		q := tx.NewSelect().Model(open).Where("open_monitor_id = ? AND probe_id = ? AND assignment_generation = ?", obs.MonitorID, obs.ProbeID, obs.AssignmentGeneration)
		if tx.Dialect().Name() == dialect.MySQL {
			q = q.For("UPDATE")
		}
		err := q.Scan(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			// The queue sets this mark only after it has sent the alert. An alert without it
			// may also come from a hub that sent its alerts during the check and had no
			// active channel.
			existingOpen, neverTold = true, open.InitialNotifiedAt == nil
			requested := commit.Incident.Status
			inc := new(probeIncidentModel)
			err = tx.NewSelect().Model(inc).Where("source_alert_id = ?", open.SourceAlertID).Scan(ctx)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				stored := incidentFromModel(inc)
				commit.Incident = &stored
			} else {
				commit.Incident.SourceAlertID = open.SourceAlertID
				commit.Incident.TransitionVersion = open.TransitionVersion
				commit.Incident.StartedAt = open.FiredAt
				commit.Incident.Status = open.Status
				commit.Incident.AckedAt = open.AckedAt
			}
			// New settings alone do not change an open outage: a new version would
			// block every alert that is still waiting to be sent.
			if requested == domain.AlertStatusResolved {
				commit.Incident.Status = requested
				commit.Incident.ConfigRevision = obs.ConfigRevision
				commit.Incident.TransitionVersion = open.TransitionVersion + 1
				commit.Incident.ResolvedAt = &obs.ObservedAt
			} else if open.Status == domain.AlertStatusAcked {
				// Still acknowledged: commit the observation without reopening or paging.
				return nil
			}
			commit.Alert = open.ToDomain()
			commit.Alert.Status = commit.Incident.Status
			commit.Alert.TransitionVersion = commit.Incident.TransitionVersion
			commit.Alert.ResolvedAt = commit.Incident.ResolvedAt
		} else if commit.Incident.Status == domain.AlertStatusResolved {
			// A legacy DOWN can have no alert (e.g. notifications were suppressed).
			return nil
		}
	}
	if commit.ResendInterval > 0 || (existingOpen && commit.Incident != nil && commit.Incident.Status == domain.AlertStatusFiring) {
		var throttle notificationThrottleModel
		q := tx.NewSelect().Model(&throttle).Where("monitor_id = ? AND probe_id = ? AND assignment_generation = ?", obs.MonitorID, obs.ProbeID, obs.AssignmentGeneration)
		if tx.Dialect().Name() == dialect.MySQL {
			q = q.For("UPDATE")
		}
		err := q.Scan(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && throttle.LastAttemptAt != nil && (commit.Incident == nil || !throttle.LastAttemptAt.Truncate(time.Microsecond).Before(commit.Incident.StartedAt.Truncate(time.Microsecond))) {
			if commit.ResendInterval <= 0 || obs.ObservedAt.Sub(*throttle.LastAttemptAt) < commit.ResendInterval {
				commit.DeliveryIntents, err = droppedDeliveriesTx(ctx, tx, obs, commit.Incident, commit.DeliveryIntents, neverTold)
				if err != nil || len(commit.DeliveryIntents) == 0 {
					return err
				}
			}
		}
	}
	if commit.Incident == nil && commit.Alert != nil {
		commit.Incident = &domain.RegionalIncident{
			SourceAlertID:        commit.Alert.SourceAlertID,
			TransitionVersion:    commit.Alert.TransitionVersion,
			ProbeID:              obs.ProbeID,
			MonitorID:            obs.MonitorID,
			AssignmentGeneration: obs.AssignmentGeneration,
			Scope:                domain.IncidentScopeRegional,
			SubjectKind:          domain.IncidentSubjectAvailability,
			Status:               commit.Alert.Status,
			StartedAt:            commit.Alert.FiredAt,
			ResolvedAt:           commit.Alert.ResolvedAt,
			AckedAt:              commit.Alert.AckedAt,
			Reason:               commit.Alert.Message,
			ConfigRevision:       obs.ConfigRevision,
		}
	}
	if commit.Alert == nil && commit.Incident != nil {
		commit.Alert = &domain.Alert{
			SourceAlertID:        commit.Incident.SourceAlertID,
			TransitionVersion:    commit.Incident.TransitionVersion,
			ProbeID:              obs.ProbeID,
			AssignmentGeneration: obs.AssignmentGeneration,
			MonitorID:            obs.MonitorID,
			Status:               commit.Incident.Status,
			Message:              commit.Incident.Reason,
			FiredAt:              commit.Incident.StartedAt,
			ResolvedAt:           commit.Incident.ResolvedAt,
			AckedAt:              commit.Incident.AckedAt,
		}
	}

	if commit.Incident != nil {
		if commit.Incident.SourceAlertID == "" {
			if commit.Alert != nil && commit.Alert.SourceAlertID != "" {
				commit.Incident.SourceAlertID = commit.Alert.SourceAlertID
			} else if commit.Incident.Status == domain.AlertStatusFiring {
				id, err := uuid.NewRandom()
				if err != nil {
					return err
				}
				commit.Incident.SourceAlertID = id.String()
			} else if commit.Incident.Status == domain.AlertStatusResolved {
				var existingSourceID string
				var existingVersion int64
				err := tx.NewSelect().TableExpr("alerts").Column("source_alert_id", "transition_version").
					Where("open_monitor_id = ? AND probe_id = ? AND assignment_generation = ?", obs.MonitorID, obs.ProbeID, obs.AssignmentGeneration).
					Scan(ctx, &existingSourceID, &existingVersion)
				if err == nil {
					commit.Incident.SourceAlertID = existingSourceID
					commit.Incident.TransitionVersion = existingVersion + 1
				} else {
					var inc probeIncidentModel
					if err := tx.NewSelect().Model(&inc).
						Where("monitor_id = ? AND probe_id = ? AND assignment_generation = ? AND status = ?", obs.MonitorID, obs.ProbeID, obs.AssignmentGeneration, domain.AlertStatusFiring).
						Scan(ctx); err == nil {
						commit.Incident.SourceAlertID = inc.SourceAlertID
						commit.Incident.TransitionVersion = inc.TransitionVersion + 1
					}
				}
			}
		}

		if commit.Incident.SourceAlertID != "" {
			var existingInc probeIncidentModel
			err := tx.NewSelect().Model(&existingInc).Where("source_alert_id = ?", commit.Incident.SourceAlertID).Scan(ctx)
			if err == nil {
				if commit.Incident.StartedAt.IsZero() {
					commit.Incident.StartedAt = existingInc.StartedAt
				}
				if commit.Incident.TransitionVersion == 0 {
					commit.Incident.TransitionVersion = existingInc.TransitionVersion + 1
				}
				if commit.Incident.Reason == "" {
					commit.Incident.Reason = existingInc.Reason
				}
				if commit.Incident.SubjectKind == "" {
					commit.Incident.SubjectKind = existingInc.SubjectKind
				}
				if commit.Incident.ConditionKind == "" && existingInc.ConditionKind != nil {
					commit.Incident.ConditionKind = *existingInc.ConditionKind
				}
				if commit.Incident.CertificateThreshold == 0 && existingInc.CertificateThreshold != nil {
					commit.Incident.CertificateThreshold = int64(*existingInc.CertificateThreshold)
				}
				if commit.Incident.HubIncidentID == 0 {
					commit.Incident.HubIncidentID = existingInc.HubIncidentID
				}
			}
		}

		if commit.Alert != nil {
			commit.Alert.SourceAlertID = commit.Incident.SourceAlertID
			if commit.Alert.TransitionVersion == 0 {
				commit.Alert.TransitionVersion = commit.Incident.TransitionVersion
			}
			if commit.Alert.FiredAt.IsZero() {
				commit.Alert.FiredAt = commit.Incident.StartedAt
			}
		}

		if err := bindCommitIncident(obs, commit.Incident); err != nil {
			return err
		}
		if err := putIncidentTx(ctx, tx, commit.Incident); err != nil {
			return err
		}

		switch commit.Incident.Status {
		case domain.AlertStatusFiring:
			existingAlert := new(AlertModel)
			alertQuery := tx.NewSelect().Model(existingAlert).
				Where("open_monitor_id = ? AND probe_id = ? AND assignment_generation = ?", obs.MonitorID, obs.ProbeID, obs.AssignmentGeneration)
			if tx.Dialect().Name() == dialect.MySQL {
				alertQuery = alertQuery.For("UPDATE")
			}
			err := alertQuery.Scan(ctx)
			if errors.Is(err, sql.ErrNoRows) {
				ackToken := ""
				if commit.Alert != nil && commit.Alert.AckToken != "" {
					ackToken = commit.Alert.AckToken
				} else {
					ackToken, err = generateAckToken()
					if err != nil {
						return fmt.Errorf("generate acknowledgement token: %w", err)
					}
				}
				ackTokenExpiresAt := obs.ReceivedAt.UTC().Add(domain.AlertAckTokenLifetime)
				alertMsg := obs.Message
				if commit.Alert != nil && commit.Alert.Message != "" {
					alertMsg = commit.Alert.Message
				} else if alertMsg == "" {
					alertMsg = fmt.Sprintf("Monitor %d is DOWN", obs.MonitorID)
				}
				newAlert := &AlertModel{
					SourceAlertID:        commit.Incident.SourceAlertID,
					TransitionVersion:    commit.Incident.TransitionVersion,
					ProbeID:              obs.ProbeID,
					AssignmentGeneration: obs.AssignmentGeneration,
					MonitorID:            obs.MonitorID,
					Status:               domain.AlertStatusFiring,
					Message:              alertMsg,
					FiredAt:              commit.Incident.StartedAt,
					AckToken:             ackToken,
					AckTokenExpiresAt:    ackTokenExpiresAt,
					OpenMonitorID:        &obs.MonitorID,
					CreatedAt:            obs.ReceivedAt,
					UpdatedAt:            obs.ReceivedAt,
				}
				if _, err := tx.NewInsert().Model(newAlert).Exec(ctx); err != nil {
					return fmt.Errorf("insert alert: %w", probeRegistryError(err))
				}
				if commit.Alert != nil {
					commit.Alert.ID = newAlert.ID
					commit.Alert.SourceAlertID = newAlert.SourceAlertID
					commit.Alert.TransitionVersion = newAlert.TransitionVersion
					commit.Alert.AckToken = newAlert.AckToken
					commit.Alert.AckTokenExpiresAt = newAlert.AckTokenExpiresAt
					commit.Alert.OpenMonitorID = newAlert.OpenMonitorID
					commit.Alert.Status = newAlert.Status
					commit.Alert.FiredAt = newAlert.FiredAt
				}
				if commit.Escalation != nil {
					// The active revision can still have a policy that was just deleted.
					exists, err := escalationPolicyExistsTx(ctx, tx, commit.Escalation.PolicyID)
					if err != nil {
						return err
					}
					if !exists {
						commit.Escalation = nil
					}
				}
				if commit.Escalation != nil {
					esc := &AlertEscalationModel{
						AlertID:   newAlert.ID,
						MonitorID: obs.MonitorID,
						PolicyID:  commit.Escalation.PolicyID,
						NextStep:  commit.Escalation.NextStep,
						NextRunAt: commit.Escalation.NextRunAt,
						Status:    domain.EscalationStatePending,
						CreatedAt: obs.ReceivedAt,
						UpdatedAt: obs.ReceivedAt,
					}
					if _, err := tx.NewInsert().Model(esc).Exec(ctx); err != nil {
						return fmt.Errorf("insert escalation: %w", probeRegistryError(err))
					}
					commit.Escalation.ID = esc.ID
					commit.Escalation.AlertID = newAlert.ID
				}
			} else if err != nil {
				return err
			} else {
				if existingAlert.SourceAlertID != commit.Incident.SourceAlertID {
					return ports.ErrConflict
				}
				if commit.Alert != nil {
					commit.Alert.ID = existingAlert.ID
					commit.Alert.SourceAlertID = existingAlert.SourceAlertID
					commit.Alert.TransitionVersion = existingAlert.TransitionVersion
					commit.Alert.AckToken = existingAlert.AckToken
					commit.Alert.AckTokenExpiresAt = existingAlert.AckTokenExpiresAt
					commit.Alert.OpenMonitorID = existingAlert.OpenMonitorID
					commit.Alert.Status = existingAlert.Status
					commit.Alert.FiredAt = existingAlert.FiredAt
				}
			}

		case domain.AlertStatusResolved:
			existingAlert := new(AlertModel)
			alertQuery := tx.NewSelect().Model(existingAlert).
				Where("source_alert_id = ?", commit.Incident.SourceAlertID)
			if tx.Dialect().Name() == dialect.MySQL {
				alertQuery = alertQuery.For("UPDATE")
			}
			err := alertQuery.Scan(ctx)
			if err == nil {
				if existingAlert.Status != domain.AlertStatusResolved {
					resolvedAt := obs.ObservedAt
					if commit.Incident.ResolvedAt != nil {
						resolvedAt = *commit.Incident.ResolvedAt
					}
					if _, err := tx.NewUpdate().TableExpr("alerts").
						Set("status = ?", domain.AlertStatusResolved).
						Set("resolved_at = ?", resolvedAt).
						Set("open_monitor_id = NULL").
						Set("transition_version = ?", commit.Incident.TransitionVersion).
						Set("updated_at = ?", obs.ReceivedAt).
						Where("id = ? AND status IN (?, ?)", existingAlert.ID, domain.AlertStatusFiring, domain.AlertStatusAcked).
						Exec(ctx); err != nil {
						return fmt.Errorf("resolve alert: %w", probeRegistryError(err))
					}
				}
				if commit.Alert != nil {
					commit.Alert.ID = existingAlert.ID
					commit.Alert.SourceAlertID = existingAlert.SourceAlertID
					commit.Alert.TransitionVersion = commit.Incident.TransitionVersion
					commit.Alert.Status = domain.AlertStatusResolved
					commit.Alert.ResolvedAt = commit.Incident.ResolvedAt
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}

			if _, err := tx.NewUpdate().TableExpr("alert_escalations").
				Set("status = ?", domain.EscalationStateCanceled).
				Set("updated_at = ?", obs.ReceivedAt).
				Where("alert_id IN (SELECT id FROM alerts WHERE source_alert_id = ?) AND status IN (?, ?)", commit.Incident.SourceAlertID, domain.EscalationStatePending, "leased").
				Exec(ctx); err != nil {
				return fmt.Errorf("cancel escalation on resolve: %w", probeRegistryError(err))
			}

			if _, err := tx.NewUpdate().TableExpr("probe_delivery_intents").
				Set("status = ?", domain.DeliveryStatusSuperseded).
				Set("outcome_at = ?", obs.ReceivedAt).
				Where("source_alert_id = ? AND status IN (?, ?)", commit.Incident.SourceAlertID, domain.DeliveryStatusPending, domain.DeliveryStatusRetrying).
				Exec(ctx); err != nil {
				return fmt.Errorf("supersede deliveries on resolve: %w", probeRegistryError(err))
			}
		}
	}

	// Without an active channel nobody is told, so the outage alert stays due.
	if commit.ThrottleUpdate && len(commit.DeliveryIntents) > 0 {
		throttle := &notificationThrottleModel{
			MonitorID:            obs.MonitorID,
			ProbeID:              obs.ProbeID,
			AssignmentGeneration: obs.AssignmentGeneration,
			LastAttemptAt:        &obs.ObservedAt,
		}
		insert := tx.NewInsert().Model(throttle)
		if tx.Dialect().Name() == dialect.MySQL {
			insert = insert.On("DUPLICATE KEY UPDATE").Set("last_attempt_at = VALUES(last_attempt_at)")
		} else {
			insert = insert.On("CONFLICT (monitor_id, probe_id, assignment_generation) DO UPDATE").Set("last_attempt_at = EXCLUDED.last_attempt_at")
		}
		if _, err := insert.Exec(ctx); err != nil {
			return fmt.Errorf("update notification throttle: %w", probeRegistryError(err))
		}
	}
	if commit.ThrottleClear || (commit.Incident != nil && commit.Incident.Status == domain.AlertStatusResolved) {
		if _, err := tx.NewDelete().TableExpr("notification_throttles").
			Where("monitor_id = ? AND probe_id = ? AND assignment_generation = ?", obs.MonitorID, obs.ProbeID, obs.AssignmentGeneration).
			Exec(ctx); err != nil {
			return fmt.Errorf("clear notification throttle: %w", probeRegistryError(err))
		}
	}

	if commit.Incident != nil && commit.Incident.Status == domain.AlertStatusResolved {
		for i := range commit.DeliveryIntents {
			intent := &commit.DeliveryIntents[i]
			sent, err := tx.NewSelect().TableExpr("probe_delivery_intents").Where("source_alert_id = ? AND notification_id = ? AND check_status = ? AND status = ?", commit.Incident.SourceAlertID, intent.NotificationID, domain.StatusDown, domain.DeliveryStatusSent).Exists(ctx)
			if err != nil {
				return err
			}
			if !sent {
				intent.EventKind = domain.DeliveryEventIncidentSummary
			}
		}
	}
	return enqueueDeliveryIntentsTx(ctx, tx, obs, commit.Incident, commit.DeliveryIntents)
}

// droppedDeliveriesTx keeps the intents for channels where every alert of this
// outage was dropped before it was sent, for example by a maintenance window.
// Nobody was told there, so the alert is due again while the monitor still fails. If that
// is true of every channel, it is due for all of them: the dropped ones may have been
// replaced. Escalation steps don't count for that, because they have their own channels.
// neverTold says that the alert was not sent during a check, before the hub had remote
// probes. If the queue has nothing about the outage either, the alert is due for all channels.
func droppedDeliveriesTx(ctx context.Context, tx bun.Tx, obs domain.RegionalObservation, incident *domain.RegionalIncident, intents []domain.DeliveryIntent, neverTold bool) ([]domain.DeliveryIntent, error) {
	// After the clock was set back, an alert would seem older than its outage and
	// every check would raise another one. Wait until the clock has caught up.
	if incident == nil || len(intents) == 0 || obs.ObservedAt.Before(incident.StartedAt) {
		return nil, nil
	}
	var channels []int64
	if err := tx.NewSelect().TableExpr("probe_delivery_intents").Column("notification_id").
		Where("probe_id = ? AND source_alert_id = ?", obs.ProbeID, incident.SourceAlertID).
		Group("notification_id").Having("SUM(CASE WHEN status <> ? THEN 1 ELSE 0 END) = 0", domain.DeliveryStatusSuperseded).
		Scan(ctx, &channels); err != nil {
		return nil, fmt.Errorf("read dropped deliveries: %w", err)
	}
	if len(channels) == 0 {
		if !neverTold {
			return nil, nil
		}
		queued, err := tx.NewSelect().TableExpr("probe_delivery_intents").
			Where("probe_id = ? AND source_alert_id = ?", obs.ProbeID, incident.SourceAlertID).Exists(ctx)
		if err != nil {
			return nil, fmt.Errorf("read deliveries of the outage: %w", err)
		}
		if queued {
			return nil, nil
		}
		return intents, nil
	}
	told, err := tx.NewSelect().TableExpr("probe_delivery_intents").
		Where("probe_id = ? AND source_alert_id = ? AND escalation_step = 0 AND status <> ?", obs.ProbeID, incident.SourceAlertID, domain.DeliveryStatusSuperseded).
		Exists(ctx)
	if err != nil {
		return nil, fmt.Errorf("read other deliveries of the outage: %w", err)
	}
	if !told {
		return intents, nil
	}
	return slices.DeleteFunc(slices.Clone(intents), func(intent domain.DeliveryIntent) bool {
		return !slices.Contains(channels, intent.NotificationID)
	}), nil
}

func commitIncidentAndDeliveriesTx(ctx context.Context, tx bun.Tx, obs domain.RegionalObservation, incident *domain.RegionalIncident, intents []domain.DeliveryIntent) error {
	commit := &domain.LocalHeartbeatCommit{
		Incident:        incident,
		DeliveryIntents: intents,
	}
	return commitLifecycleAndDeliveriesTx(ctx, tx, obs, commit)
}

// GetDeliveryIntent returns durable source work in exactly one probe scope.
func (r *RegionalCommitStore) GetDeliveryIntent(ctx context.Context, probeID, deliveryID string) (*domain.QueuedDelivery, error) {
	if err := validateOutboxProbe(probeID); err != nil {
		return nil, err
	}
	id, err := canonicalIdentity("delivery_id", deliveryID)
	if err != nil {
		return nil, err
	}
	row := new(deliveryIntentModel)
	if err := r.db.NewSelect().Model(row).Where("delivery_id = ? AND probe_id = ?", id, probeID).Scan(ctx); err != nil {
		return nil, fmt.Errorf("get delivery intent: %w", probeRegistryError(err))
	}
	out := row.queued()
	return &out, nil
}

// ClaimDeliveries reserves bounded due work without holding locks during I/O.
// MariaDB locks selected rows; SQLite obtains the writer lock before reading.
func (r *RegionalCommitStore) ClaimDeliveries(ctx context.Context, probeID string, at time.Time, lease time.Duration, limit int) ([]domain.QueuedDelivery, error) {
	return r.claimDeliveries(ctx, probeID, at, time.Time{}, lease, limit, nil)
}

// ClaimNextDelivery is ClaimDeliveries for one intent that became due at since or later,
// without those for busy channels.
func (r *RegionalCommitStore) ClaimNextDelivery(ctx context.Context, probeID string, at, since time.Time, lease time.Duration, busy []int64) (*domain.QueuedDelivery, error) {
	claimed, err := r.claimDeliveries(ctx, probeID, at, since, lease, 1, busy)
	if err != nil || len(claimed) == 0 {
		return nil, err
	}
	return &claimed[0], nil
}

// OldestDueDelivery asks for each status on its own. Only then the index leads past all
// finished intents.
func (r *RegionalCommitStore) OldestDueDelivery(ctx context.Context, probeID string, at time.Time) (time.Time, error) {
	if err := validateOutboxProbe(probeID); err != nil {
		return time.Time{}, err
	}
	dbNow, err := replayDatabaseTime(ctx, r.db)
	if err != nil {
		return time.Time{}, fmt.Errorf("oldest due delivery: %w", err)
	}
	var oldest time.Time
	for _, status := range []string{domain.DeliveryStatusPending, domain.DeliveryStatusRetrying, domain.DeliveryStatusLeased} {
		var rows []deliveryIntentModel
		if err := dueDeliveries(r.db.NewSelect().Model(&rows).Column("available_at"), probeID, outboxTime(at), dbNow).
			Where("intent.status = ?", status).ForceIndex("idx_probe_delivery_status").Limit(1).Scan(ctx); err != nil {
			return time.Time{}, fmt.Errorf("oldest due delivery: %w", err)
		}
		if len(rows) > 0 && (oldest.IsZero() || rows[0].AvailableAt.Before(oldest)) {
			oldest = rows[0].AvailableAt.UTC()
		}
	}
	return oldest, nil
}

const finishedDeliveryBatch = 1000

// DeleteFinishedDeliveries deletes the intents that were due before the given time and are
// sent, failed or dropped, and returns how many. During an outage every channel keeps its
// newest alert with each of these results, because they tell whether somebody knows about
// the outage. The outcomes stay in the delivery history. Every replica may run this.
func (r *RegionalCommitStore) DeleteFinishedDeliveries(ctx context.Context, before time.Time) (int, error) {
	before = outboxTime(before)
	var probes []string
	if err := r.db.NewSelect().Table("probes").Column("id").Scan(ctx, &probes); err != nil {
		return 0, fmt.Errorf("delete finished deliveries: %w", err)
	}
	deleted := 0
	for _, probeID := range probes {
		for _, status := range []string{domain.DeliveryStatusSent, domain.DeliveryStatusFailed, domain.DeliveryStatusSuperseded} {
			for more := true; more; {
				var ids []string
				// Without a join, MariaDB has to follow the index. Otherwise it may sort everything
				// that is left again for every batch.
				if err := r.db.NewSelect().TableExpr("probe_delivery_intents AS intent").Column("intent.delivery_id").ForceIndex("idx_probe_delivery_status").
					Where("intent.probe_id = ? AND intent.status = ? AND intent.available_at < ?", probeID, status, before).
					Where(`EXISTS (SELECT 1 FROM probe_incidents AS inc
 WHERE inc.source_alert_id = intent.source_alert_id AND inc.status = ? AND inc.resolved_at < ?)
 OR EXISTS (SELECT 1 FROM probe_delivery_intents AS newer
 WHERE newer.source_alert_id = intent.source_alert_id AND newer.notification_id = intent.notification_id
 AND newer.status = intent.status AND newer.check_status = intent.check_status AND newer.available_at > intent.available_at)`, domain.AlertStatusResolved, before).
					OrderExpr("intent.available_at ASC").Limit(finishedDeliveryBatch).Scan(ctx, &ids); err != nil {
					return deleted, fmt.Errorf("select finished deliveries: %w", err)
				}
				if more = len(ids) == finishedDeliveryBatch; len(ids) == 0 {
					continue
				}
				// Finished intents never change, so nothing can happen to them in between.
				result, err := r.db.NewDelete().Table("probe_delivery_intents").Where("delivery_id IN (?)", bun.List(ids)).Exec(ctx)
				if err != nil {
					return deleted, fmt.Errorf("delete finished deliveries: %w", err)
				}
				n, err := result.RowsAffected()
				deleted += int(n)
				if err != nil {
					return deleted, fmt.Errorf("delete finished deliveries: %w", err)
				}
			}
		}
	}
	return deleted, nil
}

func (r *RegionalCommitStore) claimDeliveries(ctx context.Context, probeID string, at, since time.Time, lease time.Duration, limit int, busy []int64) ([]domain.QueuedDelivery, error) {
	if err := validateOutboxProbe(probeID); err != nil {
		return nil, err
	}
	if at.IsZero() || lease < time.Microsecond || lease > 15*time.Minute || limit < 1 || limit > 100 {
		return nil, fmt.Errorf("delivery claim bounds: %w", domain.ErrValidation)
	}
	at = outboxTime(at)
	until := outboxTime(at.Add(lease))
	var claimed []domain.QueuedDelivery
	err := retryOutboxClaim(ctx, func() error {
		return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			claimed = nil // a retried attempt starts over
			return claimDeliveriesTx(ctx, tx, probeID, at, until, since, lease, limit, busy, &claimed)
		})
	})
	if err != nil {
		return nil, fmt.Errorf("claim deliveries: %w", err)
	}
	return claimed, nil
}

// dueDeliveries selects the intents of a probe that can be claimed, the longest due first.
func dueDeliveries(q *bun.SelectQuery, probeID string, at, dbNow time.Time) *bun.SelectQuery {
	return q.
		Where("intent.probe_id = ?", probeID).
		Where("(intent.event_kind = ? AND intent.available_at <= ?) OR (intent.event_kind <> ? AND intent.available_at <= ?)", domain.DeliveryEventProbeConnection, dbNow, domain.DeliveryEventProbeConnection, at).
		Where("intent.attempt < ?", int64(math.MaxInt64)).
		Where("intent.status IN (?, ?) OR (intent.status = ? AND ((intent.event_kind = ? AND intent.lease_until <= ?) OR (intent.event_kind <> ? AND intent.lease_until <= ?)))",
			domain.DeliveryStatusPending, domain.DeliveryStatusRetrying, domain.DeliveryStatusLeased, domain.DeliveryEventProbeConnection, dbNow, domain.DeliveryEventProbeConnection, at).
		Where(`((intent.event_kind = 'probe_connection' AND EXISTS (SELECT 1 FROM probe_hub_watchdog_incidents AS owned
 JOIN probes AS p ON p.id = owned.probe_id WHERE owned.source_alert_id = intent.source_alert_id AND owned.probe_id = intent.probe_id AND p.enabled = ?))
 OR (intent.event_kind <> 'probe_connection' AND intent.assignment_generation = (SELECT assignment.generation FROM monitor_probe_assignments AS assignment
 WHERE assignment.monitor_id = intent.monitor_id AND assignment.probe_id = intent.probe_id
 AND assignment.active = ?)))`, true, true).
		OrderExpr("intent.available_at ASC, intent.created_at ASC, intent.delivery_id ASC")
}

// claimDeliveriesTx is one claim attempt. retryOutboxClaim may rerun it whole.
func claimDeliveriesTx(ctx context.Context, tx bun.Tx, probeID string, at, until, since time.Time, lease time.Duration, limit int, busy []int64, claimed *[]domain.QueuedDelivery) error {
	if err := lockSQLiteOutbox(ctx, tx); err != nil {
		return err
	}
	dbNow, err := replayDatabaseTime(ctx, tx)
	if err != nil {
		return err
	}
	var rows []deliveryIntentModel
	q := dueDeliveries(tx.NewSelect().Model(&rows), probeID, at, dbNow).Limit(int64(limit))
	if !since.IsZero() {
		q = q.Where("intent.available_at >= ?", outboxTime(since))
	}
	if len(busy) > 0 {
		q = q.Where("intent.notification_id NOT IN (?)", bun.List(busy))
	}
	if tx.Dialect().Name() == dialect.MySQL {
		// This index has the right order. With another one, MariaDB would lock all due
		// intents to sort them, and the other claims would find nothing.
		q = q.ForceIndex("idx_probe_delivery_due").For("UPDATE SKIP LOCKED")
	}
	if err := q.Scan(ctx); err != nil {
		return err
	}
	for i := range rows {
		row := &rows[i]
		token := rand.Text()
		claimAt, claimUntil := at, until
		if row.EventKind == domain.DeliveryEventProbeConnection {
			// Watchdog provider authority uses DB time too. Mixing caller
			// lease time with the DB authorization clock rejects healthy
			// workers under ordinary cross-host clock skew.
			claimAt, claimUntil = dbNow, outboxTime(dbNow.Add(lease))
		}
		row.Status, row.Attempt, row.LeaseToken, row.LeasedAt, row.LeaseUntil = domain.DeliveryStatusLeased, row.Attempt+1, &token, &claimAt, &claimUntil
		if _, err := tx.NewUpdate().Model(row).Column("status", "attempt", "lease_token", "leased_at", "lease_until").WherePK().Exec(ctx); err != nil {
			return err
		}
		*claimed = append(*claimed, row.queued())
	}
	return nil
}

// FinishDelivery records one fenced result and its mirrored outcome atomically.
// Stored metadata, not caller-supplied channel or incident fields, owns the outcome.
func (r *RegionalCommitStore) FinishDelivery(ctx context.Context, claim domain.DeliveryClaim, result domain.DeliveryResult) error {
	if err := validateOutboxProbe(claim.ProbeID); err != nil {
		return err
	}
	id, err := canonicalIdentity("delivery_id", claim.DeliveryID)
	if err != nil {
		return err
	}
	if claim.Attempt < 1 || claim.LeaseToken == "" || len(claim.LeaseToken) > 64 {
		return fmt.Errorf("delivery claim identity: %w", domain.ErrValidation)
	}
	if err := validateDeliveryResult(result); err != nil {
		return err
	}
	result.At = outboxTime(result.At)
	if !result.RetryAt.IsZero() {
		result.RetryAt = outboxTime(result.RetryAt)
		if !result.RetryAt.After(result.At) {
			return fmt.Errorf("delivery retry precision: %w", domain.ErrValidation)
		}
	}
	// Establish the immutable parent before taking locks, then use the same
	// parent -> intent order as enqueue/mirroring on MariaDB. Recheck the scoped
	// intent under its lock; deletion between these reads fails without effects.
	var sourceAlertID string
	if err := r.db.NewSelect().TableExpr("probe_delivery_intents").Column("source_alert_id").
		Where("delivery_id = ? AND probe_id = ?", id, claim.ProbeID).Scan(ctx, &sourceAlertID); err != nil {
		return probeRegistryError(err)
	}
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if tx.Dialect().Name() == dialect.MySQL {
			// The outcome below refers to the registration. Another send for the same
			// incident locks the registration before the incident, so do the same here.
			// Otherwise a save that waits for the registration closes a lock cycle.
			var probeID string
			if err := tx.NewRaw("SELECT id FROM probes WHERE id = ? LOCK IN SHARE MODE", claim.ProbeID).Scan(ctx, &probeID); err != nil {
				return probeRegistryError(err)
			}
		}
		if _, err := lockDeliveryIncident(ctx, tx, sourceAlertID); err != nil {
			return err
		}
		row := new(deliveryIntentModel)
		q := tx.NewSelect().Model(row).Where("delivery_id = ? AND probe_id = ?", id, claim.ProbeID)
		if tx.Dialect().Name() == dialect.MySQL {
			q = q.For("UPDATE")
		}
		if err := q.Scan(ctx); err != nil {
			return fmt.Errorf("finish delivery lookup: %w", probeRegistryError(err))
		}
		if row.Attempt != claim.Attempt || row.LeaseToken == nil || *row.LeaseToken != claim.LeaseToken {
			return ports.ErrConflict
		}
		if row.Status != domain.DeliveryStatusLeased {
			if sameDeliveryResult(row, result) {
				return nil
			}
			return ports.ErrConflict
		}
		authorityAt := result.At
		if row.EventKind == domain.DeliveryEventProbeConnection {
			var err error
			authorityAt, err = replayDatabaseTime(ctx, tx)
			if err != nil {
				return err
			}
		}
		if row.LeaseUntil == nil || row.LeasedAt == nil || authorityAt.Before(row.LeasedAt.UTC()) || !authorityAt.Before(row.LeaseUntil.UTC()) {
			return ports.ErrConflict
		}
		outcome := domain.RegionalDelivery{
			DeliveryID: row.DeliveryID, SourceAlertID: row.SourceAlertID, SourceTransitionVersion: row.SourceTransitionVersion,
			ProbeID: row.ProbeID, NotificationID: row.NotificationID, NotificationVersion: row.NotificationVersion,
			EventKind: row.EventKind, Attempt: row.Attempt, Status: result.Status, ErrorCode: result.ErrorCode, ObservedAt: result.At,
		}
		if err := putDeliveryTx(ctx, tx, &outcome, true); err != nil {
			return err
		}
		row.Status, row.LeaseUntil, row.OutcomeAt = result.Status, nil, &result.At
		row.ErrorCode = nil
		if result.ErrorCode != "" {
			row.ErrorCode = &result.ErrorCode
		}
		if result.Status == domain.DeliveryStatusRetrying {
			row.AvailableAt = result.RetryAt
		}
		_, err := tx.NewUpdate().Model(row).Column("status", "lease_until", "outcome_at", "error_code", "available_at").WherePK().Exec(ctx)
		return err
	})
}

func enqueueDeliveryIntentsTx(ctx context.Context, tx bun.Tx, obs domain.RegionalObservation, incident *domain.RegionalIncident, intents []domain.DeliveryIntent) error {
	if len(intents) == 0 {
		return nil
	}
	if len(intents) > 100 || incident == nil || incident.SubjectKind != domain.IncidentSubjectAvailability ||
		incident.ConfigRevision > obs.ConfigRevision ||
		(incident.Status != domain.AlertStatusFiring && incident.Status != domain.AlertStatusResolved) ||
		(incident.Status == domain.AlertStatusFiring && obs.Status != domain.StatusDown) ||
		(incident.Status == domain.AlertStatusResolved && obs.Status != domain.StatusUp) || len(obs.Message) > 65535 {
		return fmt.Errorf("availability delivery context: %w", domain.ErrValidation)
	}
	for i := range intents {
		intent := &intents[i]
		if intent.DeliveryID == "" {
			id, err := uuid.NewRandom()
			if err != nil {
				return err
			}
			intent.DeliveryID = id.String()
		}
		if intent.SourceAlertID == "" {
			intent.SourceAlertID = incident.SourceAlertID
		}
		if intent.SourceTransitionVersion == 0 {
			intent.SourceTransitionVersion = incident.TransitionVersion
		}
		if intent.ProbeID == "" {
			intent.ProbeID = incident.ProbeID
		}
		if intent.AvailableAt.IsZero() {
			intent.AvailableAt = obs.ObservedAt
		}
		if intent.EventKind == "" {
			intent.EventKind = domain.DeliveryEventStatusChange
		}
		id, err := canonicalIdentity("delivery_id", intent.DeliveryID)
		if err != nil {
			return err
		}
		sourceID, err := canonicalIdentity("source_alert_id", intent.SourceAlertID)
		if err != nil {
			return err
		}
		if sourceID != incident.SourceAlertID || intent.SourceTransitionVersion != incident.TransitionVersion || intent.ProbeID != incident.ProbeID {
			return fmt.Errorf("delivery incident identity: %w", ports.ErrConflict)
		}
		if intent.NotificationID < 1 || intent.NotificationVersion < 1 || intent.NotificationVersion != obs.ConfigRevision || intent.AvailableAt.IsZero() ||
			(intent.EventKind != domain.DeliveryEventStatusChange && intent.EventKind != domain.DeliveryEventIncidentSummary) ||
			(intent.EventKind == domain.DeliveryEventIncidentSummary && incident.Status != domain.AlertStatusResolved) {
			return fmt.Errorf("delivery intent: %w", domain.ErrValidation)
		}
		exists, err := deliveryIDExistsTx(ctx, tx, "probe_delivery_events", id)
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("delivery identity already mirrored: %w", ports.ErrConflict)
		}
		row := deliveryIntentModel{
			DeliveryID: id, SourceAlertID: sourceID, SourceTransitionVersion: intent.SourceTransitionVersion,
			ProbeID: intent.ProbeID, NotificationID: intent.NotificationID, NotificationVersion: intent.NotificationVersion,
			EventKind: intent.EventKind, AvailableAt: outboxTime(intent.AvailableAt),
			MonitorID: obs.MonitorID, AssignmentGeneration: obs.AssignmentGeneration,
			StreamID: obs.StreamID, SourceSeq: obs.Seq, ConfigRevision: obs.ConfigRevision,
			CheckStatus: int(obs.Status), CheckOutput: obs.Message, ObservedAt: outboxTime(obs.ObservedAt),
			IncidentStatus: incident.Status, StartedAt: outboxTime(incident.StartedAt),
			Status: domain.DeliveryStatusPending, CreatedAt: outboxTime(obs.ReceivedAt),
		}
		if incident.ResolvedAt != nil {
			resolved := outboxTime(*incident.ResolvedAt)
			row.ResolvedAt = &resolved
		}
		if _, err := tx.NewInsert().Model(&row).Exec(ctx); err != nil {
			return fmt.Errorf("enqueue delivery: %w", probeRegistryError(err))
		}
	}
	return nil
}

// escalationPolicyExistsTx keeps the policy until the transaction ends. The shared lock is
// the one that the foreign key of an escalation takes, so it does not block others who
// read the settings.
func escalationPolicyExistsTx(ctx context.Context, tx bun.Tx, id int64) (bool, error) {
	query := "SELECT id FROM escalation_policies WHERE id = ?"
	if tx.Dialect().Name() == dialect.MySQL {
		query += " LOCK IN SHARE MODE"
	}
	err := tx.NewRaw(query, id).Scan(ctx, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func lockSQLiteOutbox(ctx context.Context, tx bun.Tx) error {
	if tx.Dialect().Name() != dialect.SQLite {
		return nil
	}
	// A write statement takes SQLite's database writer lock even with no rows.
	// Never read first and then try to upgrade a stale transaction snapshot.
	_, err := tx.ExecContext(ctx, "UPDATE probe_delivery_intents SET attempt = attempt WHERE 1 = 0")
	return err
}

func deliveryIDExistsTx(ctx context.Context, tx bun.Tx, table, id string) (bool, error) {
	var found string
	q := tx.NewSelect().Table(table).Column("delivery_id").Where("delivery_id = ?", id)
	if tx.Dialect().Name() == dialect.MySQL {
		// Use a current read after waiting on the incident lock; the transaction
		// may have read observation state before another writer committed.
		q = q.For("UPDATE")
	}
	err := q.Scan(ctx, &found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func lockSQLiteIncidents(ctx context.Context, tx bun.Tx) error {
	if tx.Dialect().Name() != dialect.SQLite {
		return nil
	}
	_, err := tx.ExecContext(ctx, "UPDATE probe_incidents SET transition_version = transition_version WHERE 1 = 0")
	return err
}

func lockDeliveryIncident(ctx context.Context, tx bun.Tx, id string) (*probeIncidentModel, error) {
	if err := lockSQLiteIncidents(ctx, tx); err != nil {
		return nil, err
	}
	row := new(probeIncidentModel)
	q := tx.NewSelect().Model(row).Where("source_alert_id = ?", id)
	if tx.Dialect().Name() == dialect.MySQL {
		q = q.For("UPDATE")
	}
	if err := q.Scan(ctx); err != nil {
		return nil, probeRegistryError(err)
	}
	return row, nil
}

func validateOutboxProbe(probeID string) error {
	if probeID != domain.LocalProbeID && !validRemoteProbeID(probeID) {
		return fmt.Errorf("delivery probe: %w", domain.ErrValidation)
	}
	return nil
}

func validateDeliveryResult(result domain.DeliveryResult) error {
	if result.At.IsZero() {
		return fmt.Errorf("delivery result time: %w", domain.ErrValidation)
	}
	switch result.Status {
	case domain.DeliveryStatusRetrying, domain.DeliveryStatusFailed:
		if !validDeliveryErrorCode(result.ErrorCode) {
			return fmt.Errorf("delivery diagnostic code: %w", domain.ErrValidation)
		}
	case domain.DeliveryStatusSent, domain.DeliveryStatusSuperseded:
		if result.ErrorCode != "" {
			return fmt.Errorf("delivery diagnostic code: %w", domain.ErrValidation)
		}
	default:
		return fmt.Errorf("delivery result status: %w", domain.ErrValidation)
	}
	if result.Status == domain.DeliveryStatusRetrying {
		if !result.RetryAt.After(result.At) {
			return fmt.Errorf("delivery retry time: %w", domain.ErrValidation)
		}
	} else if !result.RetryAt.IsZero() {
		return fmt.Errorf("terminal delivery retry: %w", domain.ErrValidation)
	}
	return nil
}

func validDeliveryErrorCode(code string) bool {
	if len(code) < 1 || len(code) > 128 || code[0] < 'a' || code[0] > 'z' {
		return false
	}
	for _, c := range code {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func sameDeliveryResult(row *deliveryIntentModel, result domain.DeliveryResult) bool {
	code := ""
	if row.ErrorCode != nil {
		code = *row.ErrorCode
	}
	return row.Status == result.Status && code == result.ErrorCode && row.OutcomeAt != nil && row.OutcomeAt.Equal(result.At) &&
		(result.Status != domain.DeliveryStatusRetrying || row.AvailableAt.Equal(result.RetryAt))
}

func outboxTime(at time.Time) time.Time { return at.UTC().Truncate(time.Microsecond) }

func (m *deliveryIntentModel) queued() domain.QueuedDelivery {
	out := domain.QueuedDelivery{
		DeliveryIntent: domain.DeliveryIntent{
			DeliveryID: m.DeliveryID, SourceAlertID: m.SourceAlertID, SourceTransitionVersion: m.SourceTransitionVersion,
			ProbeID: m.ProbeID, NotificationID: m.NotificationID, NotificationVersion: m.NotificationVersion,
			EventKind: m.EventKind, AvailableAt: m.AvailableAt.UTC(),
			EscalationPolicyID: m.EscalationPolicyID, EscalationStep: m.EscalationStep,
		},
		MonitorID: m.MonitorID, AssignmentGeneration: m.AssignmentGeneration,
		StreamID: m.StreamID, SourceSeq: m.SourceSeq, ConfigRevision: m.ConfigRevision,
		CheckStatus: domain.Status(m.CheckStatus), CheckOutput: m.CheckOutput, ObservedAt: m.ObservedAt.UTC(),
		IncidentStatus: m.IncidentStatus, StartedAt: m.StartedAt.UTC(), ResolvedAt: utcPtr(m.ResolvedAt),
		Status: m.Status, Attempt: m.Attempt, LeasedAt: utcPtr(m.LeasedAt), LeaseUntil: utcPtr(m.LeaseUntil), OutcomeAt: utcPtr(m.OutcomeAt), CreatedAt: m.CreatedAt.UTC(),
	}
	if m.LeaseToken != nil {
		out.LeaseToken = *m.LeaseToken
	}
	if m.ErrorCode != nil {
		out.ErrorCode = *m.ErrorCode
	}
	return out
}
