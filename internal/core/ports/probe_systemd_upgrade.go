package ports

import (
	"context"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// ProbeUpgradeJournal serializes manual upgrades with cleanup and the active
// enrollment. Only a newly acknowledged consume may authorize a host effect.
type ProbeUpgradeJournal interface {
	Start(ctx context.Context, req domain.ProbeUpgradeStart) (op *domain.ProbeUpgradeOperation, fresh bool, err error)
	Observe(ctx context.Context, probeID, upgradeID string) (*domain.ProbeUpgradeOperation, error)
	Consume(ctx context.Context, intent domain.ProbeUpgradeIntent, nonce [32]byte) error
	Confirm(ctx context.Context, intent domain.ProbeUpgradeIntent) error
	Finish(ctx context.Context, intent domain.ProbeUpgradeIntent, outcome string) error
}

// ProbeUpgradeTransport verifies target bytes before asking to consume. It
// invokes confirm after restart, before releasing the last known-good binary.
type ProbeUpgradeTransport interface {
	DeploymentFingerprint(ctx context.Context, key []byte) (string, error)
	Apply(ctx context.Context, i domain.ProbeUpgradeIntent, key []byte, consume func(context.Context, [32]byte) error, confirm func(context.Context) error) string
}
