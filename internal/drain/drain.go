// Package drain counts request handlers in progress so a shutdown can wait
// for them.
//
// A bare sync.WaitGroup doesn't fit: a handler calls Add(1) itself, and once
// a server is shutting down an already-accepted connection can still start
// one while Wait runs. Add from zero concurrent with Wait breaks the
// WaitGroup contract, and that handler isn't waited for. A Tracker refuses
// new handlers once Wait has begun instead, so every handler it lets run is
// one Wait waits for.
package drain

import (
	"fmt"
	"sync"
	"time"
)

// Tracker counts handlers in progress. The zero value is ready to use. It
// must not be copied after first use.
type Tracker struct {
	mu      sync.Mutex
	n       int
	closing bool
	// idle is closed when closing and n reaches 0. Made by Wait, only
	// when it has to wait.
	idle chan struct{}
}

// Start counts a handler in. It returns false once Wait has been called:
// the server is shutting down, and the handler should answer at once
// (refuse) without calling Done.
func (t *Tracker) Start() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return false
	}
	t.n++
	return true
}

// Done counts a handler out. Call it exactly once for each Start that
// returned true.
func (t *Tracker) Done() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.n <= 0 {
		// A Done without its Start is a bug in the caller; don't let it
		// drive the count negative and confuse Wait.
		panic("drain: Done without Start")
	}
	t.n--
	if t.n == 0 && t.idle != nil {
		close(t.idle)
		t.idle = nil
	}
}

// Running is the number of handlers in progress.
func (t *Tracker) Running() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.n
}

// Wait stops new handlers from starting (Start returns false from now on)
// and waits up to timeout for the running ones to finish. It returns an
// error saying how many are left if some are still running then. Calling
// it again is safe.
func (t *Tracker) Wait(timeout time.Duration) error {
	t.mu.Lock()
	t.closing = true
	if t.n == 0 {
		t.mu.Unlock()
		return nil
	}
	if t.idle == nil {
		t.idle = make(chan struct{})
	}
	idle := t.idle
	t.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-idle:
		return nil
	case <-timer.C:
		return fmt.Errorf("%d still running after %v", t.Running(), timeout)
	}
}
