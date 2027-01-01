package scheduler

import (
	"context"
	"sync"
	"time"
)

// defaultCheckConcurrency bounds how many monitor checks run at once.
//
// A restart (or every monitor sharing the same interval) used to `go runCheck`
// for every due monitor in the same tick. At 60 monitors that is 60 concurrent
// heartbeat writes plus, for mysql/mariadb checkers, 60 extra sessions on the
// target — enough to exhaust MariaDB (Error 1040) while the dashboard is also
// loading. Sized under the default MariaDB pool (10) so Record() does not queue
// behind the checkers.
const defaultCheckConcurrency = 8

// checkStopTimeout limits how long a stopped scheduler waits for its checks. Most of them end
// at once, but a result that is being stored may still send its alert.
const checkStopTimeout = 10 * time.Second

type checkSlots struct {
	sem     chan struct{}
	running sync.WaitGroup
}

func newCheckSlots(n int) *checkSlots {
	if n < 1 {
		n = defaultCheckConcurrency
	}
	return &checkSlots{sem: make(chan struct{}, n)}
}

func (s *checkSlots) acquire(ctx context.Context) bool {
	select {
	case s.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *checkSlots) release() {
	<-s.sem
}

// start runs a check in the background as soon as there is a free slot, unless ctx ends first.
func (s *checkSlots) start(ctx context.Context, run func()) {
	s.running.Go(func() {
		if !s.acquire(ctx) {
			return
		}
		defer s.release()
		run()
	})
}

// wait reports whether all started checks ended within the limit.
func (s *checkSlots) wait(limit time.Duration) bool {
	ended := make(chan struct{})
	go func() {
		s.running.Wait()
		close(ended)
	}()
	select {
	case <-ended:
		return true
	case <-time.After(limit):
		return false
	}
}
