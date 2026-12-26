package mariadb

import (
	"context"
	"database/sql"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
)

// statements runs a write that is not part of a transaction again if InnoDB ended it to
// resolve a deadlock. Deletes need this most: they lock a row before the links to it, but
// reading all settings for a new revision locks the links first. Nothing of such a write
// is stored, so it can simply run again. An insert that returns its new ID is a query, so
// it does not come here.
type statements struct{ *sql.DB }

var _ bun.ConnResolver = statements{}

// ResolveConn is called for every query that has no transaction or connection of its own.
func (s statements) ResolveConn(context.Context, bun.Query) bun.IConn { return s }

func (s statements) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	var result sql.Result
	err := retryDeadlock(ctx, func() (err error) {
		result, err = s.DB.ExecContext(ctx, query, args...)
		return err
	})
	return result, err
}

// runInTx does the same for several writes that belong together. These can also lose to a
// change that is newer than their snapshot, for example a renewed lease of the monitor. fn
// can run more than once, so it must not do anything outside the database.
func runInTx(ctx context.Context, db *bun.DB, options *sql.TxOptions, fn func(context.Context, bun.Tx) error) error {
	for attempt := 0; ; attempt++ {
		err := db.RunInTx(ctx, options, fn)
		if attempt >= 3 || ctx.Err() != nil || !repository.LostToWriter(err) {
			return err
		}
	}
}
