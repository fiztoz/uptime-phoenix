package repository

import (
	"context"

	"github.com/uptrace/bun"
)

// PruneExpired removes at most 128 expired pending codes and four expired
// issued grants per call. Issued grants may cascade many refresh generations.
// Never prune based on access expiry, revocation or the age of a spent digest.
func (s *MCPOAuthStore) PruneExpired(ctx context.Context) error {
	if err := s.pruneExpired(ctx, "issued_at IS NULL AND code_expires_at <= "+s.clock, "code_expires_at", 128); err != nil {
		return err
	}
	return s.pruneExpired(ctx, "issued_at IS NOT NULL AND expires_at <= "+s.clock, "expires_at", 4)
}

func (s *MCPOAuthStore) pruneExpired(ctx context.Context, predicate, deadline string, limit int64) error {
	var ids []int64
	err := s.db.NewSelect().Table("mcp_oauth_grants").Column("id").
		Where(predicate).Order(deadline, "id").Limit(limit).Scan(ctx, &ids)
	if err != nil || len(ids) == 0 {
		return err
	}
	// Candidate IDs are hints only. Recheck the lifecycle and database time
	// on the delete, including when a competing cleaner has already run.
	_, err = s.db.NewDelete().Table("mcp_oauth_grants").
		Where("id IN (?)", bun.List(ids)).Where(predicate).Exec(ctx)
	return err
}
