package pipeline

import (
	"context"
	"sync"
	"time"
)

// jobBudget is a context whose deadline can be pushed back while it is
// running. The turn starts with the normal 10-minute budget; when
// cursor_task starts, the budget is extended so the synchronous Cursor
// run (which has its own 30-minute deadline) is not cut off by the turn
// deadline, and the model still has time afterwards to verify and reply.
// Explicit cancellation (session abort) still cancels immediately.
type jobBudget struct {
	parent context.Context // carries explicit cancellation only
	cancel context.CancelFunc

	mu       sync.Mutex
	deadline time.Time
	timer    *time.Timer
	done     chan struct{}
	err      error
}

func newJobBudget(d time.Duration) *jobBudget {
	parent, cancel := context.WithCancel(context.Background())
	b := &jobBudget{parent: parent, cancel: cancel, deadline: time.Now().Add(d), done: make(chan struct{})}
	b.timer = time.AfterFunc(d, b.expire)
	go func() {
		select {
		case <-parent.Done():
			b.finish(context.Canceled)
		case <-b.done:
		}
	}()
	return b
}

func (b *jobBudget) expire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return
	}
	// A Reset races with a firing timer; re-check the deadline.
	if rem := time.Until(b.deadline); rem > 0 {
		b.timer.Reset(rem)
		return
	}
	b.err = context.DeadlineExceeded
	close(b.done)
}

func (b *jobBudget) finish(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return
	}
	b.err = err
	b.timer.Stop()
	close(b.done)
}

// Cancel stops the budget as an explicit cancellation.
func (b *jobBudget) Cancel() {
	b.cancel()
	b.finish(context.Canceled)
}

// ExtendFor pushes the deadline to at least now+d. It never shortens it
// and does nothing once the budget has ended.
func (b *jobBudget) ExtendFor(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return
	}
	want := time.Now().Add(d)
	if want.After(b.deadline) {
		b.deadline = want
		b.timer.Reset(time.Until(want))
	}
}

func (b *jobBudget) Deadline() (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.deadline, true
}

func (b *jobBudget) Done() <-chan struct{} { return b.done }

func (b *jobBudget) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

func (b *jobBudget) Value(key any) any { return b.parent.Value(key) }
