package services

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// subscriberMailTimeout bounds one announcement to all subscribers of a page.
const subscriberMailTimeout = 30 * time.Minute

var errSubscriberMailClosed = errors.New("the server is shutting down")

// subscriberMailQueue sends announcements after the request that caused them has
// ended. Announcements of one page keep their order; pages do not wait for each
// other.
type subscriberMailQueue struct {
	mu      sync.Mutex
	closed  bool
	last    map[int64]chan struct{} // closed when the newest announcement of a page is done
	running sync.WaitGroup

	stopped context.Context // ends every announcement at shutdown
	stop    context.CancelFunc
}

func newSubscriberMailQueue() *subscriberMailQueue {
	q := &subscriberMailQueue{last: make(map[int64]chan struct{})}
	q.stopped, q.stop = context.WithCancel(context.Background())
	return q
}

// add runs send in the background with the values of ctx, but not its
// cancellation. It reports false once the queue is closed.
func (q *subscriberMailQueue) add(ctx context.Context, pageID int64, send func(context.Context)) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	previous, done := q.last[pageID], make(chan struct{})
	q.last[pageID] = done
	q.running.Add(1)
	go func() {
		defer q.running.Done()
		defer q.finish(pageID, done)
		if previous != nil {
			<-previous
		}
		sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), subscriberMailTimeout)
		defer cancel()
		defer context.AfterFunc(q.stopped, cancel)()
		send(sendCtx)
	}()
	return true
}

func (q *subscriberMailQueue) finish(pageID int64, done chan struct{}) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.last[pageID] == done {
		delete(q.last, pageID)
	}
	close(done)
}

// close refuses new announcements and waits for the running ones. When ctx ends
// first it stops them, so that nothing uses the database after it returns.
func (q *subscriberMailQueue) close(ctx context.Context) error {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	defer q.stop()

	finished := make(chan struct{})
	go func() {
		q.running.Wait()
		close(finished)
	}()
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
	}
	q.stop()
	<-finished
	return fmt.Errorf("subscriber mail was cut off: %w", ctx.Err())
}
