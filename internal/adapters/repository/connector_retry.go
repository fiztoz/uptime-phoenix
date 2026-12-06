package repository

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/go-sql-driver/mysql"
)

// retryConnectorDeadlock retries only complete database-only operations. Error
// 1213 rolls back the entire InnoDB transaction, so each attempt must reacquire
// registration/reset locks, resample DB time and revalidate all ownership fences.
// Callbacks must not publish events or mutate inputs between attempts. Lease
// results are returned only after commit; every error returns an empty lease.
// Cancellation while recovering retains both the context and the engine error.
func retryConnectorDeadlock(ctx context.Context, operation func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		err := operation()
		var deadlock *mysql.MySQLError
		if !errors.As(err, &deadlock) || deadlock.Number != 1213 {
			return err
		}
		if attempt < 3 {
			timer := time.NewTimer(time.Duration((1<<attempt)*5+rand.IntN(5)) * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("connector deadlock recovery interrupted: %w: %w", ctxErr, err)
		}
		if attempt >= 3 {
			return err
		}
	}
}
