package edge

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

const maxMetadataBytes = 64 << 20

// Retire only old terminal metadata. Serialized telemetry and command receipts
// own independent retention rules and are never rewritten or ACKed here.
// Keep one successful DOWN receipt per channel of an open availability incident
// for recovery classification; redundant old resend receipts may still expire.
// Keep the newest alert of each channel of an open incident if it was sent or
// dropped: it shows whether the channel was told or the alert is still due.
// All alerts of a lost connection have the same source_seq, so none is the newest. Keep
// one with each result for every channel: one that was not dropped is enough to know that
// the alert is not due again.
func (s *Store) retainMetadata(ctx context.Context, tx bun.Tx, i domain.EdgeIdentity, now time.Time) error {
	cutoff := now.UTC().Add(-max(s.retention.MaxAge, 7*24*time.Hour)).UnixMicro()
	queries := []string{
		`DELETE FROM edge_delivery_outbox WHERE delivery_id IN (
 SELECT delivery_id FROM edge_delivery_outbox WHERE status IN ('sent','failed','superseded') AND outcome_at < ?
 AND NOT (status='sent' AND check_status=0 AND EXISTS (
 SELECT 1 FROM edge_alerts a WHERE a.source_alert_id=edge_delivery_outbox.source_alert_id AND a.subject_kind='availability' AND a.status IN ('firing','acked'))
 AND NOT EXISTS (SELECT 1 FROM edge_delivery_outbox d WHERE d.source_alert_id=edge_delivery_outbox.source_alert_id
 AND d.notification_id=edge_delivery_outbox.notification_id AND d.status='sent' AND d.check_status=0
 AND (d.source_seq,d.delivery_id) > (edge_delivery_outbox.source_seq,edge_delivery_outbox.delivery_id)))
 AND NOT ((status<>'failed' OR event_kind='probe_connection') AND EXISTS (
 SELECT 1 FROM edge_alerts a WHERE a.source_alert_id=edge_delivery_outbox.source_alert_id AND a.status='firing')
 AND NOT EXISTS (SELECT 1 FROM edge_delivery_outbox d WHERE d.source_alert_id=edge_delivery_outbox.source_alert_id
 AND d.notification_id=edge_delivery_outbox.notification_id
 AND (d.status=edge_delivery_outbox.status OR edge_delivery_outbox.event_kind<>'probe_connection')
 AND (d.source_seq,d.delivery_id) > (edge_delivery_outbox.source_seq,edge_delivery_outbox.delivery_id)))
 ORDER BY outcome_at, delivery_id LIMIT 512)`,
		`DELETE FROM edge_regional_state WHERE (monitor_id,generation) IN (
 SELECT s.monitor_id,s.generation FROM edge_regional_state s WHERE s.observed_at < ?
 AND NOT EXISTS (SELECT 1 FROM edge_assignments a WHERE a.monitor_id=s.monitor_id AND a.generation=s.generation AND a.revision=? AND a.active=1)
 AND NOT EXISTS (SELECT 1 FROM edge_alerts a WHERE a.monitor_id=s.monitor_id AND a.generation=s.generation AND a.status IN ('firing','acked'))
 ORDER BY s.observed_at,s.monitor_id,s.generation LIMIT 512)`,
		// A certificate cursor is retired with its assignment once the incident it
		// points at has resolved and aged out. This must run before the alert delete
		// below, whose guard refuses any alert a cursor still references.
		`DELETE FROM edge_cert_alert_state WHERE (monitor_id,generation) IN (
 SELECT c.monitor_id,c.generation FROM edge_cert_alert_state c WHERE c.updated_at < ?
 AND NOT EXISTS (SELECT 1 FROM edge_assignments a WHERE a.monitor_id=c.monitor_id AND a.generation=c.generation AND a.revision=? AND a.active=1)
 AND (c.source_alert_id IS NULL OR EXISTS (SELECT 1 FROM edge_alerts a WHERE a.source_alert_id=c.source_alert_id AND a.status='resolved' AND a.resolved_at < ?))
 ORDER BY c.updated_at,c.monitor_id,c.generation LIMIT 512)`,
		// Evaluated condition state is bounded by live assignments exactly like the
		// certificate cursor and is pruned with them. A row still pointing at an
		// incident keeps it alive through the alert guard above.
		`DELETE FROM edge_condition_state WHERE (monitor_id,generation) IN (
 SELECT c.monitor_id,c.generation FROM edge_condition_state c WHERE c.observed_at < ?
 AND NOT EXISTS (SELECT 1 FROM edge_assignments a WHERE a.monitor_id=c.monitor_id AND a.generation=c.generation AND a.revision=? AND a.active=1)
 AND (c.alert_source_id = '' OR EXISTS (SELECT 1 FROM edge_alerts a WHERE a.source_alert_id=c.alert_source_id AND a.status='resolved'))
 ORDER BY c.observed_at,c.monitor_id,c.generation LIMIT 512)`,
		`DELETE FROM edge_alerts WHERE source_alert_id IN (
 SELECT a.source_alert_id FROM edge_alerts a WHERE a.status='resolved' AND a.resolved_at < ?
 AND NOT EXISTS (SELECT 1 FROM edge_delivery_outbox d WHERE d.source_alert_id=a.source_alert_id)
 AND NOT EXISTS (SELECT 1 FROM edge_regional_state s WHERE s.source_alert_id=a.source_alert_id)
 AND NOT EXISTS (SELECT 1 FROM edge_cert_alert_state c WHERE c.source_alert_id=a.source_alert_id)
 AND NOT EXISTS (SELECT 1 FROM edge_condition_state c WHERE c.alert_source_id=a.source_alert_id)
 AND NOT EXISTS (SELECT 1 FROM edge_watchdog_state w WHERE w.source_alert_id=a.source_alert_id)
 ORDER BY a.resolved_at,a.source_alert_id LIMIT 512)`,
		// An unfinished delivery needs every configuration applied since it was
		// queued, to show that its channel never changed in between.
		`DELETE FROM edge_config WHERE revision IN (
 SELECT c.revision FROM edge_config c WHERE c.applied_at < ? AND c.revision<>?
 AND NOT EXISTS (SELECT 1 FROM edge_regional_state s WHERE s.config_revision=c.revision)
 AND NOT EXISTS (SELECT 1 FROM edge_cert_alert_state t WHERE t.config_revision=c.revision)
 AND NOT EXISTS (SELECT 1 FROM edge_condition_state t WHERE t.config_revision=c.revision)
 AND NOT EXISTS (SELECT 1 FROM edge_alerts a WHERE a.config_revision=c.revision)
 AND NOT EXISTS (SELECT 1 FROM edge_delivery_outbox d WHERE d.config_revision=c.revision)
 AND NOT EXISTS (SELECT 1 FROM edge_delivery_outbox d WHERE d.status IN ('pending','leased','retrying') AND d.config_revision<c.revision)
 AND NOT EXISTS (SELECT 1 FROM edge_watchdog_state w WHERE w.config_revision=c.revision)
 ORDER BY c.applied_at,c.revision LIMIT 512)`,
	}
	for n, query := range queries {
		args := []any{cutoff}
		if n == 1 || n == 2 || n == 3 || n == 5 {
			args = append(args, i.ConfigRevision)
		}
		if n == 2 {
			args = append(args, cutoff)
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}
