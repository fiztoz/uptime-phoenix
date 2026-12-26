package bootstrap

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/logger"
)

// Old rows are deleted soon after the start and then every hour. A failure must not end
// that.
func TestProbeCleanupLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, stop := context.WithCancel(t.Context())
		var runs []time.Duration
		done := make(chan struct{})
		go func() {
			defer close(done)
			probeCleanupLoop(ctx, "cleanup", 7*24*time.Hour, func(ctx context.Context, before time.Time) (int, error) {
				runs = append(runs, time.Since(start))
				if age := time.Since(before); age != 7*24*time.Hour || before.Location() != time.UTC {
					t.Errorf("deletes rows from before %v, %v ago", before, age)
				}
				<-ctx.Done() // The database does not answer.
				return 0, errors.New("the database does not answer")
			}, logger.New("error"))
		}()
		time.Sleep(3 * time.Hour)
		stop()
		<-done
		want := []time.Duration{time.Minute, 71 * time.Minute, 141 * time.Minute}
		if !slices.Equal(runs, want) {
			t.Fatalf("runs after %v, want %v", runs, want)
		}
	})
}
