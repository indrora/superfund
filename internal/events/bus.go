package events

import (
	"errors"
	"sync"
	"sync/atomic"

	"charm.land/log/v2"
)

// Recorder persists events before they are fanned out. *Log implements it.
type Recorder interface {
	Record(ev *Event) error
}

// ErrClosed is returned by Publish after Close.
var ErrClosed = errors.New("events: bus closed")

// Bus records events and fans them out to subscribers. Delivery is
// best-effort: a subscriber whose buffer is full misses the event (with a
// warning), so a slow indexer can never stall a push.
type Bus struct {
	rec Recorder
	log *log.Logger

	mu     sync.RWMutex
	subs   []*subscription
	closed bool
}

type subscription struct {
	name    string
	ch      chan Event
	dropped atomic.Uint64
}

// NewBus returns a bus that records through rec (which may be nil, e.g. in
// tests) before delivering.
func NewBus(rec Recorder, logger *log.Logger) *Bus {
	if logger == nil {
		logger = log.Default()
	}
	return &Bus{rec: rec, log: logger}
}

// Subscribe registers a named subscriber with a buffer of buf events. The
// channel is closed by Close.
func (b *Bus) Subscribe(name string, buf int) <-chan Event {
	if buf < 1 {
		buf = 1
	}
	s := &subscription{name: name, ch: make(chan Event, buf)}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		close(s.ch)
		return s.ch
	}
	b.subs = append(b.subs, s)
	return s.ch
}

// Publish records ev and delivers it to every subscriber. It returns the
// event as recorded (with ID and time filled in).
//
// If recording fails the error is returned, but the event is still delivered:
// losing the log entry is bad, but not indexing a push would be worse.
func (b *Bus) Publish(ev Event) (Event, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return ev, ErrClosed
	}

	var recErr error
	if b.rec != nil {
		if recErr = b.rec.Record(&ev); recErr != nil {
			b.log.Error("event not recorded", "type", ev.Type, "repo", ev.Repo, "err", recErr)
		}
	}
	for _, s := range b.subs {
		select {
		case s.ch <- ev:
		default:
			n := s.dropped.Add(1)
			b.log.Warn("event subscriber is behind; event dropped",
				"subscriber", s.name, "type", ev.Type, "repo", ev.Repo, "dropped_total", n)
		}
	}
	return ev, recErr
}

// Close stops delivery and closes every subscriber channel. Publish after
// Close returns ErrClosed.
func (b *Bus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for _, s := range b.subs {
		close(s.ch)
	}
	b.subs = nil
}
