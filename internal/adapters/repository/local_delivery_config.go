package repository

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

var _ ports.LocalDeliveryConfigReader = (*ProbeActivationStore)(nil)

// ReadAppliedLocalDelivery retains work across unrelated configuration changes.
// It never executes old settings: the returned graph is the current authenticated
// graph, and final authorization must recheck it inside its own transaction.
func (r *ProbeActivationStore) ReadAppliedLocalDelivery(ctx context.Context, notificationID, revision int64) (*domain.LocalProbeConfigDefinition, error) {
	if r == nil || r.db == nil || r.encoder == nil || notificationID < 1 || revision < 1 {
		return nil, domain.ErrValidation
	}
	var result *domain.LocalProbeConfigDefinition
	err := runConfigAuthorityTx(ctx, r.db, func(ctx context.Context, tx bun.Tx) error {
		result = nil
		current, err := readAppliedLocalTx(ctx, tx, r.encoder)
		if err != nil {
			return err
		}
		match, err := r.channels.unchangedTx(ctx, tx, r.encoder, r.protector, current, notificationID, revision)
		if err == nil && match {
			result = current
		}
		return err
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if LostToWriter(err) {
			return nil, ports.ErrSettingsNotApplied
		}
		if errors.Is(err, ports.ErrConflict) || errors.Is(err, ports.ErrNotFound) {
			return nil, err
		}
		return nil, domain.ErrInternal // Decoder/storage diagnostics may contain secrets.
	}
	return result, nil
}

// maxLocalChannelDigests bounds the memory for channel digests to a few megabytes.
// With 100 active channels it holds 1,000 revisions, far more than the saves that an
// alert waits through.
const maxLocalChannelDigests = 100_000

// localChannelVersions compares the channels in applied revisions by their digests.
type localChannelVersions struct {
	localRevisions[[sha256.Size]byte]
}

// unchangedTx requires an applied origin and compares every applied revision through
// the current one. This also catches rotation or disable/restore ABA: matching
// endpoints alone must not revive old work.
// The caller holds the normal configuration-authority transaction.
func (v *localChannelVersions) unchangedTx(ctx context.Context, tx bun.Tx, encoder ports.LocalProbeConfigEncoder, protector ports.ProbeConfigProtector, current *domain.LocalProbeConfigDefinition, notificationID, revision int64) (bool, error) {
	if current == nil || revision < 1 || revision > current.Revision {
		return false, nil
	}
	if revision == current.Revision {
		return true, nil
	}
	reader, ok := encoder.(ports.LocalProbeConfigChannelReader)
	if !ok || protector == nil {
		return false, nil // No fallback to unauthenticated old credentials.
	}
	var applied []struct {
		Revision       int64   `bun:"revision"`
		HubID          string  `bun:"hub_id"`
		SHA256         string  `bun:"sha256"`
		SnapshotHubID  *string `bun:"snapshot_hub_id"`
		SnapshotSHA256 *string `bun:"snapshot_sha256"`
	}
	if err := tx.NewSelect().Model((*probeConfigAppliedReceiptModel)(nil)).
		Column("receipt.revision", "receipt.hub_id", "receipt.sha256").
		ColumnExpr("config.hub_id AS snapshot_hub_id, config.sha256 AS snapshot_sha256").
		Join("LEFT JOIN probe_config_snapshots AS config ON config.probe_id = receipt.probe_id AND config.revision = receipt.revision").
		Where("receipt.probe_id = ? AND receipt.revision >= ? AND receipt.revision <= ?", domain.LocalProbeID, revision, current.Revision).
		OrderExpr("receipt.revision ASC").Scan(ctx, &applied); err != nil {
		return false, err
	}
	if len(applied) == 0 || applied[0].Revision != revision || applied[len(applied)-1].Revision != current.Revision {
		return false, nil
	}
	var digest [sha256.Size]byte
	for i := range applied {
		// The current revision comes first: if the channel has changed since the origin, no
		// other revision matters.
		receipt := applied[(i+len(applied)-1)%len(applied)]
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if receipt.SnapshotHubID == nil || receipt.SnapshotSHA256 == nil {
			return false, nil
		}
		if receipt.HubID != current.Target.HubID || *receipt.SnapshotHubID != receipt.HubID || *receipt.SnapshotSHA256 != receipt.SHA256 {
			return false, ports.ErrConflict
		}
		channels, err := v.open(ctx, tx, protector, localConfigVersion{receipt.Revision, receipt.HubID, receipt.SHA256}, maxLocalChannelDigests, reader.LocalDeliveryChannels)
		if err != nil {
			return false, err
		}
		channel, active := channels[notificationID]
		if i == 0 {
			digest = channel
		}
		if !active || channel != digest {
			return false, nil
		}
	}
	return true, nil
}
