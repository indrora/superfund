package repo

import (
	"errors"
	"sync"
	"time"
)

// ErrInUse means a repo directory couldn't be moved because something still
// has its files open (Windows only: there a directory can't be renamed while
// a file under it is open). Nothing was changed; the caller can try again.
var ErrInUse = errors.New("repository is in use; try again")

// DefaultBusyWait is how long a delete, rename or removal waits for open
// readers of the repo (a clone, an index build, a web page) to finish before
// it gives up with ErrInUse. It is bounded so a slow clone can't hold a push
// (which keeps the repo lock while it waits) or functl forever.
const DefaultBusyWait = 10 * time.Second

// Retry delays while waiting: start short, since most readers (web pages)
// finish in milliseconds, and cap so a long wait doesn't spin.
const (
	busyFirstDelay = 10 * time.Millisecond
	busyMaxDelay   = 250 * time.Millisecond
)

// SetBusyWait sets how long moves wait for open readers (DefaultBusyWait
// unless set). A negative d is taken as 0: try once, never wait. Set it
// before the manager is shared.
func (m *Manager) SetBusyWait(d time.Duration) {
	m.busyWait = max(d, 0)
}

// draining counts, per repo name, moves waiting for its readers to close.
// OpenRead refuses a draining repo, so a stream of new readers (a busy web
// page, a CI fetching in a loop) can't keep the directory open forever.
type draining struct {
	mu sync.Mutex
	n  map[string]int
}

func (d *draining) start(name string) (done func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.n == nil {
		d.n = make(map[string]int)
	}
	d.n[name]++
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.n[name]--; d.n[name] <= 0 {
			delete(d.n, name)
		}
	}
}

// Draining reports whether a delete, rename or removal of repo name is
// waiting for its readers to close (renameDir). Long readers (an index
// build) poll it and give up early, so the move doesn't time out with
// ErrInUse behind them.
func (m *Manager) Draining(name string) bool { return m.drain.active(name) }

func (d *draining) active(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n[name] > 0
}

// HoldReaders makes OpenRead refuse name with ErrInUse until done is
// called, exactly as a move waiting for name's readers does. It exists so
// tests of OpenRead's callers (the web server) can see a busy repository
// on every OS; a real move only drains on Windows.
func (m *Manager) HoldReaders(name string) (done func()) {
	return m.drain.start(name)
}

// renameDir renames the directory of repo name from src to dst. If open
// files block that (m.busy says so), it stops new OpenRead calls for name
// and retries until the readers have closed, for at most m.busyWait, then
// returns an error wrapping ErrInUse. name may be "" when nothing reads src
// (a trash entry).
func (m *Manager) renameDir(name, src, dst string) error {
	err := m.rename(src, dst)
	if err == nil || !m.busy(err) {
		return err
	}
	if name != "" {
		defer m.drain.start(name)()
	}
	deadline := time.Now().Add(m.busyWait)
	for delay := busyFirstDelay; time.Now().Before(deadline); delay = min(delay*2, busyMaxDelay) {
		time.Sleep(min(delay, max(time.Until(deadline), 0)))
		if err = m.rename(src, dst); err == nil || !m.busy(err) {
			return err
		}
	}
	// The OS error names server paths (both directories), so it goes to the
	// log only; callers show ErrInUse to pushers and admins as it is.
	m.log.Warn("repository still in use; gave up moving it", "repo", name, "waited", m.busyWait, "err", err)
	return ErrInUse
}
