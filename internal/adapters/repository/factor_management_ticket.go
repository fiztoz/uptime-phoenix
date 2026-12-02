package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type factorManagementTicketModel struct {
	bun.BaseModel `bun:"table:factor_management_tickets"`
	TokenHash     []byte    `bun:"token_hash,pk"`
	UserID        int64     `bun:"user_id,notnull"`
	ExpiresAt     time.Time `bun:"expires_at,notnull"`
	CreatedAt     time.Time `bun:"created_at,notnull"`
}

// FactorManagementTicketStore persists one-use factor-management tickets on
// either supported database so authorization cannot be replayed across hubs.
type FactorManagementTicketStore struct{ db *bun.DB }

// NewFactorManagementTicketStore creates a shared MariaDB/SQLite ticket store.
func NewFactorManagementTicketStore(db *bun.DB) *FactorManagementTicketStore {
	return &FactorManagementTicketStore{db: db}
}

// Issue stores only a SHA-256 ticket hash and prunes expired ticket rows.
func (r *FactorManagementTicketStore) Issue(ctx context.Context, userID int64, tokenHash [32]byte, issuedAt, expiresAt time.Time) error {
	issuedAt, expiresAt = issuedAt.UTC(), expiresAt.UTC()
	if userID <= 0 || !expiresAt.After(issuedAt) {
		return fmt.Errorf("invalid factor-management ticket")
	}
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewDelete().Model((*factorManagementTicketModel)(nil)).
			Where("expires_at <= ?", issuedAt).Exec(ctx); err != nil {
			return fmt.Errorf("prune factor-management tickets: %w", err)
		}
		row := &factorManagementTicketModel{
			TokenHash: tokenHash[:],
			UserID:    userID,
			ExpiresAt: expiresAt,
			CreatedAt: issuedAt,
		}
		if _, err := tx.NewInsert().Model(row).Exec(ctx); err != nil {
			return fmt.Errorf("store factor-management ticket: %w", err)
		}
		return nil
	})
}

// Consume atomically deletes one matching unexpired ticket. RowsAffected is
// the cross-process replay fence: concurrent callers can have one winner.
func (r *FactorManagementTicketStore) Consume(ctx context.Context, userID int64, tokenHash [32]byte, at time.Time) (bool, error) {
	res, err := r.db.NewDelete().Model((*factorManagementTicketModel)(nil)).
		Where("token_hash = ?", tokenHash[:]).
		Where("user_id = ?", userID).
		Where("expires_at > ?", at.UTC()).
		Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("consume factor-management ticket: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("consume factor-management ticket result: %w", err)
	}
	return n == 1, nil
}

var _ ports.FactorManagementTicketRepository = (*FactorManagementTicketStore)(nil)
