package repository

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// CertificateDaysStore reads the certificates of many monitors at once.
type CertificateDaysStore struct{ db *bun.DB }

// NewCertificateDaysStore creates a CertificateDaysStore for either engine.
func NewCertificateDaysStore(db *bun.DB) *CertificateDaysStore { return &CertificateDaysStore{db: db} }

// currentCertificate keeps the rows that AuxiliaryScope would read, for every
// region: a removed or replaced assignment leaves its old certificate behind.
const currentCertificate = `(
	EXISTS (SELECT 1 FROM monitor_probe_assignments AS a
	 WHERE a.monitor_id = tls_info_model.monitor_id AND a.probe_id = tls_info_model.probe_id
	 AND a.active = 1 AND a.generation = tls_info_model.assignment_generation)
	OR (tls_info_model.probe_id = 'local' AND tls_info_model.assignment_generation = 1 AND NOT EXISTS
	 (SELECT 1 FROM monitor_probe_assignment_sets AS s WHERE s.monitor_id = tls_info_model.monitor_id))
)`

// CertificateDays implements ports.CertificateDaysReader.
func (r *CertificateDaysStore) CertificateDays(ctx context.Context, monitorIDs []int64) (map[int64]int, error) {
	out := make(map[int64]int)
	for _, chunk := range chunkMonitorIDs(monitorIDs) {
		var rows []TLSInfoModel
		if err := r.db.NewSelect().Model(&rows).
			Where("tls_info_model.monitor_id IN (?)", bun.List(chunk)).
			Where(currentCertificate).
			Scan(ctx); err != nil {
			return nil, fmt.Errorf("list certificates: %w", err)
		}
		for i := range rows {
			info, err := rows[i].ToPort()
			if err != nil || info.NotAfter.IsZero() {
				continue // No usable expiry, as on the monitor page.
			}
			if days, ok := out[info.MonitorID]; !ok || info.DaysRemaining < days {
				out[info.MonitorID] = info.DaysRemaining
			}
		}
	}
	return out, nil
}

var _ ports.CertificateDaysReader = (*CertificateDaysStore)(nil)
