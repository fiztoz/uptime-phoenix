package repository

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

var _ ports.RegionalIncidentLog = (*RegionalCommitStore)(nil)

// listedIncidents selects a monitor's remote incidents that nobody removed.
const listedIncidents = `inc.monitor_id = ? AND inc.scope = ? AND inc.probe_id <> ?
	AND NOT EXISTS (SELECT 1 FROM probe_incident_dismissals AS dis WHERE dis.source_alert_id = inc.source_alert_id)`

// RecentIncidents implements ports.RegionalIncidentLog.
func (r *RegionalCommitStore) RecentIncidents(ctx context.Context, monitorID int64, limit int) ([]domain.RegionalIncidentRecord, int, error) {
	if monitorID < 1 || limit < 1 {
		return nil, 0, fmt.Errorf("invalid incident list: %w", domain.ErrValidation)
	}
	newest := func(rows *[]probeIncidentModel, status string) *bun.SelectQuery {
		return r.db.NewSelect().Model(rows).
			Where(listedIncidents, monitorID, string(domain.IncidentScopeRegional), domain.LocalProbeID).
			Where(status, domain.AlertStatusResolved).
			OrderExpr("inc.started_at DESC, inc.hub_incident_id DESC")
	}
	var open, resolved []probeIncidentModel
	if err := newest(&open, "inc.status <> ?").Scan(ctx); err != nil {
		return nil, 0, fmt.Errorf("list open incidents: %w", err)
	}
	total, err := newest(&resolved, "inc.status = ?").Limit(int64(limit)).ScanAndCount(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("list resolved incidents: %w", err)
	}
	out := make([]domain.RegionalIncidentRecord, 0, len(open)+len(resolved))
	seen := make(map[string]bool, len(open))
	for i := range open {
		seen[open[i].SourceAlertID] = true
		out = append(out, domain.RegionalIncidentRecord{RegionalIncident: incidentFromModel(&open[i])})
	}
	for i := range resolved {
		// One that was resolved between the two reads is already listed as open.
		if seen[resolved[i].SourceAlertID] {
			total--
			continue
		}
		out = append(out, domain.RegionalIncidentRecord{RegionalIncident: incidentFromModel(&resolved[i])})
	}
	return out, int(total), r.fillCauses(ctx, monitorID, out)
}

// fillCauses reads the check that opened each incident: the one the probe made
// at the moment the incident started.
func (r *RegionalCommitStore) fillCauses(ctx context.Context, monitorID int64, records []domain.RegionalIncidentRecord) error {
	const batch = 200
	type key struct {
		probe string
		at    int64
	}
	for start := 0; start < len(records); start += batch {
		part := records[start:min(start+batch, len(records))]
		index := make(map[key]*domain.RegionalIncidentRecord, len(part))
		var probes []string
		times := make([]time.Time, 0, len(part))
		for i := range part {
			if part[i].SubjectKind != domain.IncidentSubjectAvailability {
				continue
			}
			index[key{part[i].ProbeID, part[i].StartedAt.UnixMicro()}] = &part[i]
			if !slices.Contains(probes, part[i].ProbeID) {
				probes = append(probes, part[i].ProbeID)
			}
			times = append(times, part[i].StartedAt.UTC())
		}
		if len(times) == 0 {
			continue
		}
		var checks []struct {
			ProbeID    string    `bun:"probe_id"`
			ObservedAt time.Time `bun:"observed_at"`
			Message    string    `bun:"message"`
		}
		if err := r.db.NewSelect().Table("probe_observations").Column("probe_id", "observed_at", "message").
			Where("monitor_id = ? AND probe_id IN (?) AND observed_at IN (?)", monitorID, bun.List(probes), bun.List(times)).
			Scan(ctx, &checks); err != nil {
			return fmt.Errorf("read incident causes: %w", err)
		}
		for _, check := range checks {
			if record := index[key{check.ProbeID, check.ObservedAt.UnixMicro()}]; record != nil {
				record.Cause = check.Message
			}
		}
	}
	return nil
}

// DismissIncident implements ports.RegionalIncidentLog.
func (r *RegionalCommitStore) DismissIncident(ctx context.Context, monitorID int64, sourceAlertID string, at time.Time) error {
	id, err := canonicalIdentity("source_alert_id", sourceAlertID)
	if err != nil {
		return err
	}
	row := new(probeIncidentModel)
	if err := r.db.NewSelect().Model(row).Column("status").
		Where("inc.source_alert_id = ? AND inc.monitor_id = ? AND inc.scope = ? AND inc.probe_id <> ?",
			id, monitorID, string(domain.IncidentScopeRegional), domain.LocalProbeID).Scan(ctx); err != nil {
		return fmt.Errorf("find incident: %w", probeRegistryError(err))
	}
	// Resolved is final, so the incident cannot open again after this check.
	if row.Status != domain.AlertStatusResolved {
		return ports.ErrConflict
	}
	_, err = r.dismiss(ctx, []string{id}, at)
	return err
}

// DismissResolved implements ports.RegionalIncidentLog.
func (r *RegionalCommitStore) DismissResolved(ctx context.Context, monitorID int64, at time.Time) (int64, error) {
	var ids []string
	if err := r.db.NewSelect().Model((*probeIncidentModel)(nil)).Column("source_alert_id").
		Where(listedIncidents, monitorID, string(domain.IncidentScopeRegional), domain.LocalProbeID).
		Where("inc.status = ?", domain.AlertStatusResolved).Scan(ctx, &ids); err != nil {
		return 0, fmt.Errorf("find resolved incidents: %w", err)
	}
	var removed int64
	for chunk := range slices.Chunk(ids, 500) {
		n, err := r.dismiss(ctx, chunk, at)
		removed += n
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}

type incidentDismissalModel struct {
	bun.BaseModel `bun:"table:probe_incident_dismissals"`
	SourceAlertID string    `bun:"source_alert_id,pk"`
	DismissedAt   time.Time `bun:"dismissed_at"`
}

func (r *RegionalCommitStore) dismiss(ctx context.Context, ids []string, at time.Time) (int64, error) {
	rows := make([]incidentDismissalModel, len(ids))
	for i, id := range ids {
		rows[i] = incidentDismissalModel{SourceAlertID: id, DismissedAt: at.UTC()}
	}
	res, err := r.db.NewInsert().Model(&rows).Ignore().Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("remove incidents from the list: %w", err)
	}
	return res.RowsAffected()
}
