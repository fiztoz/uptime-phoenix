package repository

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"

	"github.com/go-sql-driver/mysql"
)

func TestConnectorDeadlockRetryContract(t *testing.T) {
	sentinel := errors.New("non retryable")
	for _, tc := range []struct {
		name     string
		err      error
		attempts int
		cancelAt int
	}{
		{"success", nil, 1, 0},
		{"ordinary", sentinel, 1, 0},
		{"lock wait", &mysql.MySQLError{Number: 1205}, 1, 0},
		{"dirty read", &mysql.MySQLError{Number: 1020}, 1, 0},
		{"ambiguous connection", driver.ErrBadConn, 1, 0},
		{"duplicate", &mysql.MySQLError{Number: 1062}, 1, 0},
		{"exhausted", fmt.Errorf("wrapped: %w", &mysql.MySQLError{Number: 1213}), 4, 0},
		{"canceled", &mysql.MySQLError{Number: 1213}, 1, 1},
		{"canceled on final attempt", &mysql.MySQLError{Number: 1213}, 4, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			attempts := 0
			err := retryConnectorDeadlock(ctx, func() error {
				attempts++
				if attempts == tc.cancelAt {
					cancel()
				}
				return tc.err
			})
			if attempts != tc.attempts {
				t.Fatalf("attempts=%d want=%d", attempts, tc.attempts)
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("error=%v, want original error %v", err, tc.err)
			}
			if tc.cancelAt > 0 && !errors.Is(err, context.Canceled) {
				t.Fatalf("error=%v, want context cancellation", err)
			}
		})
	}
	t.Run("already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := retryConnectorDeadlock(ctx, func() error { t.Fatal("operation ran"); return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
	t.Run("recovers", func(t *testing.T) {
		calls := 0
		err := retryConnectorDeadlock(t.Context(), func() error {
			calls++
			if calls == 1 {
				return &mysql.MySQLError{Number: 1213}
			}
			return nil
		})
		if err != nil || calls != 2 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	})
}
