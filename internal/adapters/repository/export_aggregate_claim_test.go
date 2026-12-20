package repository

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// ClaimAggregateCandidatesForTest runs only the locked phase of
// ClaimAggregateDelivery on a caller-chosen candidate list, so tests can hand
// it a stale choice and prove the candidates carry no authority.
func ClaimAggregateCandidatesForTest(ctx context.Context, s *OperativeDeliveryStore, owner string, ttl time.Duration, candidates []string) (*domain.QueuedDelivery, error) {
	return s.claimAggregateCandidates(ctx, owner, ttl, candidates)
}
