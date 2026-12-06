package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ExtensionLaunchStore stores only digests of high-entropy, one-use browser credentials.
type ExtensionLaunchStore struct {
	db    *bun.DB
	clock string
}

// NewExtensionLaunchStore chooses the database's UTC epoch clock for all replicas.
func NewExtensionLaunchStore(db *bun.DB) *ExtensionLaunchStore {
	clock := "unixepoch()"
	if db.Dialect().Name() == dialect.MySQL {
		clock = "UNIX_TIMESTAMP()"
	}
	return &ExtensionLaunchStore{db: db, clock: clock}
}

// lockLaunchSubject follows the same user-row lock order as grant replacement.
// All three stored grant levels include view, including the migrated wildcard grants.
func lockLaunchSubject(ctx context.Context, tx bun.Tx, uid int64, extension string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE users SET id=id WHERE id=?", uid); err != nil {
		return err
	}
	var allowed bool
	err := tx.NewRaw(`SELECT active AND (is_admin OR EXISTS (
		SELECT 1 FROM user_extension_access g WHERE g.user_id=users.id
		AND g.extension_id IN (?, '*') AND g.level IN ('view','read','write')
	)) FROM users WHERE id=?`, extension, uid).Scan(ctx, &allowed)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !allowed) {
		return domain.ErrUnauthorized
	}
	return err
}

// IssueLaunchTicket verifies current grants and inserts a ticket that expires in 60 seconds.
func (s *ExtensionLaunchStore) IssueLaunchTicket(ctx context.Context, digest, extension, binding string, uid int64) error {
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockLaunchSubject(ctx, tx, uid, extension); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO extension_launch_tickets
			(digest,extension_id,destination_digest,user_id,expires_at) VALUES (?,?,?,?,`+s.clock+`+60)`, digest, extension, binding, uid)
		return err
	})
}

// RedeemLaunchTicket serializes with grant changes and commits one conditional deletion.
// The preliminary subject lookup runs outside the transaction to avoid a stale
// MariaDB snapshot or a read-to-write upgrade on SQLite.
func (s *ExtensionLaunchStore) RedeemLaunchTicket(ctx context.Context, digest, extension, binding string) (int64, error) {
	var uid int64
	err := s.db.NewRaw("SELECT user_id FROM extension_launch_tickets WHERE digest=? AND extension_id=? AND destination_digest=?", digest, extension, binding).Scan(ctx, &uid)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ports.ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := lockLaunchSubject(ctx, tx, uid, extension); err != nil {
			if errors.Is(err, domain.ErrUnauthorized) {
				return ports.ErrNotFound
			}
			return err
		}
		r, err := tx.ExecContext(ctx, "DELETE FROM extension_launch_tickets WHERE digest=? AND extension_id=? AND destination_digest=? AND user_id=? AND expires_at > "+s.clock, digest, extension, binding, uid)
		if err != nil {
			return err
		}
		n, err := r.RowsAffected()
		if err == nil && n != 1 {
			return ports.ErrNotFound
		}
		return err
	})
	if err != nil {
		return 0, err
	}
	return uid, nil
}

// PruneExpired drops at most one batch. Consumed tickets have already been deleted.
func (s *ExtensionLaunchStore) PruneExpired(ctx context.Context) error {
	var ids []string
	if err := s.db.NewRaw("SELECT digest FROM extension_launch_tickets WHERE expires_at <= "+s.clock+" ORDER BY expires_at LIMIT 1024").Scan(ctx, &ids); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	_, err := s.db.NewDelete().Table("extension_launch_tickets").Where("digest IN (?)", bun.List(ids)).Exec(ctx)
	return err
}
