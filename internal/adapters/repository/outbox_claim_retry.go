package repository

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/go-sql-driver/mysql"
)

// retryOutboxClaim reruns a whole delivery claim that MariaDB aborted with a
// snapshot conflict (1020) or a deadlock (1213). The claim's subqueries are
// plain consistent reads, so the first one opens a read view partway through
// the locking scan. With innodb_snapshot_isolation (default ON since 11.6.2)
// the scan then fails with 1020 on any later row that another transaction
// committed after that view, which concurrent claims and FinishDelivery do
// routinely. No isolation level avoids it: READ COMMITTED's statement view and
// SERIALIZABLE both raise it.
//
// Either error rolls the transaction back whole, and a claim performs no I/O
// beyond the database, so the callback rereads and relocks everything. It must
// reset anything it collected. Conflicts arrive in bursts when several workers
// commit together, so each retry waits a growing, jittered pause rather than
// racing the same burst. Cancellation keeps both the context and engine error.
func retryOutboxClaim(ctx context.Context, claim func() error) error {
	for attempt := 0; ; attempt++ {
		err := claim()
		var conflict *mysql.MySQLError
		if attempt >= 3 || !errors.As(err, &conflict) || (conflict.Number != 1020 && conflict.Number != 1213) {
			return err
		}
		timer := time.NewTimer(time.Duration((1<<attempt)*5+rand.IntN(5)) * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("delivery claim conflict recovery interrupted: %w: %w", ctx.Err(), err)
		case <-timer.C:
		}
	}
}
