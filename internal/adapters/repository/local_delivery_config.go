package repository

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"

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
		if lostToWriter(err) {
			return nil, ports.ErrSettingsNotApplied
		}
		if errors.Is(err, ports.ErrConflict) || errors.Is(err, ports.ErrNotFound) {
			return nil, err
		}
		return nil, domain.ErrInternal // Decoder/storage diagnostics may contain secrets.
	}
	return result, nil
}

// maxLocalChannelDigests bounds the memory of localChannelVersions to a few megabytes.
// With 100 active channels it holds 1,000 revisions, far more than the saves that an
// alert waits through.
const maxLocalChannelDigests = 100_000

// localChannelVersions remembers what each applied revision says about the channels. An
// applied revision never changes, so it is authenticated and opened only once. Otherwise
// every alert that was queued before some saves would open all revisions since then, and
// all settings stay locked meanwhile.
type localChannelVersions struct {
	mu      sync.Mutex
	opened  map[localConfigVersion]map[int64][sha256.Size]byte
	digests int
}

// localConfigVersion names an authenticated document. Its hub is always the current one.
type localConfigVersion struct {
	revision int64
	sha256   string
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
		channels, err := v.openTx(ctx, tx, reader, protector, localConfigVersion{receipt.Revision, receipt.SHA256})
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

// openTx returns the digests of the active channels in one applied revision.
func (v *localChannelVersions) openTx(ctx context.Context, tx bun.Tx, reader ports.LocalProbeConfigChannelReader, protector ports.ProbeConfigProtector, version localConfigVersion) (map[int64][sha256.Size]byte, error) {
	v.mu.Lock()
	channels, known := v.opened[version]
	v.mu.Unlock()
	if known {
		return channels, nil
	}
	var snapshot probeConfigModel
	if err := tx.NewSelect().Model(&snapshot).Where("probe_id = ? AND revision = ?", domain.LocalProbeID, version.revision).Scan(ctx); err != nil {
		return nil, err
	}
	metadata := snapshot.domain().ProbeConfigMetadata
	plain, err := protector.Open(ctx, metadata, snapshot.ProtectedPayload)
	if err != nil {
		return nil, domain.ErrInternal
	}
	defer clear(plain)
	if fmt.Sprintf("%x", sha256.Sum256(plain)) != version.sha256 {
		return nil, domain.ErrInternal
	}
	if channels, err = reader.LocalDeliveryChannels(plain, metadata.ProbeConfigTarget); err != nil {
		return nil, domain.ErrInternal
	}
	v.remember(version, channels)
	return channels, nil
}

// remember starts again with this revision when the memory is full.
func (v *localChannelVersions) remember(version localConfigVersion, channels map[int64][sha256.Size]byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.opened == nil || v.digests+len(channels) >= maxLocalChannelDigests {
		v.opened, v.digests = make(map[localConfigVersion]map[int64][sha256.Size]byte), 0
	}
	v.opened[version] = channels
	v.digests += len(channels) + 1
}
