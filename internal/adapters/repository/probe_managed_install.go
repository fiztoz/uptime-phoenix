package repository

import (
	"context"
	"fmt"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// FindProbeInstall locates an install even when enrollment failed after
// probe_init. Multiple matches are ambiguous, not a "latest host" choice.
func (s *ProbeInstallActivationStore) FindProbeInstall(ctx context.Context, probeID string) (string, error) {
	if !domain.ValidHubID(probeID) || probeID == domain.LocalProbeID {
		return "", domain.ErrValidation
	}
	var ids []string
	err := s.db.NewSelect().Model((*probeInstallActivationModel)(nil)).Column("operation_id").Where("probe_id = ?", probeID).Limit(2).Scan(ctx, &ids)
	if err != nil {
		return "", fmt.Errorf("locating managed probe install: %w", err)
	}
	switch len(ids) {
	case 0:
		return "", ports.ErrNotFound
	case 1:
		return ids[0], nil
	default:
		return "", ports.ErrConflict
	}
}
