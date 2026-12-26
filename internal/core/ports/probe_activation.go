package ports

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// LocalActivationParams carries verified candidate metadata and expected active state.
type LocalActivationParams struct {
	Target                 domain.ProbeConfigTarget
	Revision               int64
	SHA256                 string
	ExpectedActiveRevision int64
	AppliedAt              time.Time
	AssignmentCount        int
}

// ProbeConfigActivationRepository manages active configuration pointers and applied receipts.
// ActivateLocal executes under an atomic transaction with source freshness recheck.
type ProbeConfigActivationRepository interface {
	// GetActive returns the current active configuration pointer for probeID.
	// Returns ErrNotFound if no configuration has been activated.
	GetActive(ctx context.Context, probeID string) (*domain.ProbeActiveConfig, error)

	// GetReceipt returns the durable receipt for probeID and revision.
	// Returns ErrNotFound if the revision was never applied.
	GetReceipt(ctx context.Context, probeID string, revision int64) (*domain.ProbeActiveConfig, error)

	// ActivateLocal atomically verifies source freshness, checks expectedActiveRevision,
	// verifies trusted installation authority, checks candidate snapshot hash,
	// and commits the active pointer and receipt together.
	// Returns the applied receipt, or ErrConflict if source changed, revision is stale,
	// or expectedActiveRevision does not match.
	ActivateLocal(ctx context.Context, params LocalActivationParams) (*domain.ProbeActiveConfig, error)
}

// LocalAppliedConfigReader captures only settings proven to match the selected
// local snapshot. A source edit returns ErrConflict until a new activation.
type LocalAppliedConfigReader interface {
	ReadAppliedLocal(ctx context.Context) (*domain.LocalProbeConfigDefinition, error)
}

// LocalCheckSettingsReader reads the settings under which a check result can be stored. It
// opens the active revision itself, so it also answers between saving settings and
// applying them. The transaction that stores the result must still require that revision.
type LocalCheckSettingsReader interface {
	// ReadLocalCheck returns what the active revision says about a monitor. revision is the
	// one that the check used; ErrSettingsChanged means that its result is not valid
	// anymore. A caller without a check, such as a received push, passes 0. Then
	// ErrSettingsNotApplied means that the active revision does not have the monitor yet.
	ReadLocalCheck(ctx context.Context, monitorID, generation, revision int64) (*domain.LocalCheckSettings, error)
}

// LocalDeliveryConfigReader captures the current authenticated graph if the
// queued channel and its template still match the exact previously applied
// revision. A nil definition means the channel is no longer eligible. Source
// drift and unavailable storage return errors so work is retried, not discarded.
// This read is observational; final provider authorization must repeat the check.
type LocalDeliveryConfigReader interface {
	ReadAppliedLocalDelivery(ctx context.Context, notificationID, revision int64) (*domain.LocalProbeConfigDefinition, error)
}
