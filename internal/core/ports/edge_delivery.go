package ports

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// EdgeDeliveryRepository adds atomic source/config/attempt authorization to the
// outbox. A nil authorized item means the intent was superseded. ACK committed
// before authorization suppresses DOWN; already authorized I/O may complete.
// ErrStaleLocalState means another configuration was applied since the caller
// read its graph: the caller must evaluate the intent again, not retire it.
type EdgeDeliveryRepository interface {
	DeliveryOutboxRepository
	// ClaimEdgeDelivery leases the longest due intent that is not for a busy channel.
	// It returns nil if there is none.
	ClaimEdgeDelivery(ctx context.Context, probeID string, at time.Time, lease time.Duration, busy []int64) (*domain.QueuedDelivery, error)
	AuthorizeEdgeDelivery(context.Context, domain.DeliveryClaim, domain.ProbeConfigMetadata, time.Duration) (*domain.QueuedDelivery, error)
}
