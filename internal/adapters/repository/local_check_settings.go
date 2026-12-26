package repository

import (
	"context"
	"errors"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

var _ ports.LocalCheckSettingsReader = (*ProbeActivationStore)(nil)

// maxLocalCheckSettings bounds the memory for check settings to about 10 MB. Results need
// only the active revision and the ones that running checks started with.
const maxLocalCheckSettings = 20_000

// ReadLocalCheck reads immutable revisions, so it locks nothing. The transaction that
// stores the result requires that the returned revision is still active.
func (r *ProbeActivationStore) ReadLocalCheck(ctx context.Context, monitorID, generation, revision int64) (*domain.LocalCheckSettings, error) {
	if r == nil || r.db == nil || r.protector == nil || monitorID < 1 || generation < 1 || revision < 0 {
		return nil, domain.ErrValidation
	}
	active, err := r.GetActive(ctx, domain.LocalProbeID)
	if errors.Is(err, ports.ErrNotFound) {
		return nil, ports.ErrSettingsNotApplied // The hub has just started.
	}
	if err != nil {
		return nil, err
	}
	current, found, err := r.localCheck(ctx, active, monitorID)
	if err != nil {
		return nil, err
	}
	if !found || current.Generation != generation {
		if revision == 0 {
			return nil, ports.ErrSettingsNotApplied
		}
		return nil, ports.ErrSettingsChanged
	}
	if revision == 0 || revision == active.Revision {
		return &current, nil
	}
	receipt, err := r.GetReceipt(ctx, domain.LocalProbeID, revision)
	if err != nil {
		return nil, err
	}
	checked, _, err := r.localCheck(ctx, receipt, monitorID)
	if err != nil {
		return nil, err
	}
	if checked.Digest != current.Digest {
		return nil, ports.ErrSettingsChanged
	}
	return &current, nil
}

func (r *ProbeActivationStore) localCheck(ctx context.Context, applied *domain.ProbeActiveConfig, monitorID int64) (domain.LocalCheckSettings, bool, error) {
	reader, ok := r.encoder.(ports.LocalProbeConfigCheckReader)
	if !ok {
		return domain.LocalCheckSettings{}, false, domain.ErrValidation
	}
	version := localConfigVersion{applied.Revision, applied.HubID, applied.SHA256}
	checks, err := r.checks.open(ctx, r.db, r.protector, version, maxLocalCheckSettings, reader.LocalChecks)
	if err != nil {
		if ctx.Err() != nil {
			return domain.LocalCheckSettings{}, false, ctx.Err()
		}
		if !errors.Is(err, domain.ErrInternal) {
			err = probeRegistryError(err)
		}
		return domain.LocalCheckSettings{}, false, err
	}
	check, found := checks[monitorID]
	return check, found, nil
}
