package events

import (
	"cmp"
	"errors"

	"slices"
	"sync"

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
// warning), so a slow indexer can never stall a push. What it missed is not
// lost silently, though: the subscriber is told through Subscription.Missed.
type Bus struct {
	rec Recorder
	log *log.Logger

	mu     sync.RWMutex
	subs   []*Subscription
	closed bool
}

// Subscription is one subscriber's feed. Read events from C; when Missed is
// ready, events were dropped because C was full, and TakeMissed says which
// kinds, so the subscriber can make up for them (search re-checks every
// repo, hooks record that they didn't run).
type Subscription struct {
	C      <-chan Event    // closed by Bus.Close
	Missed <-chan struct{} // coalesced: one signal may stand for many drops

	name   string
	ch     chan Event
	signal chan struct{}

	mu      sync.Mutex
	missed  map[missKey]bool
	dropped uint64 // total, for the log
}

// missKey is what TakeMissed reports of a dropped event. Payloads aren't
// kept: memory stays bounded by repos × types however far behind a
// subscriber falls.
type missKey struct{ typ, repo string }

// NewBus returns a bus that records through rec (which may be nil, e.g. in
// tests) before delivering.
func NewBus(rec Recorder, logger *log.Logger) *Bus {
	if logger == nil {
		logger = log.Default()
	}
	return &Bus{rec: rec, log: logger}
}

// Subscribe registers a named subscriber with a buffer of buf events. Its
// channel is closed by Close.
func (b *Bus) Subscribe(name string, buf int) *Subscription {
	if buf < 1 {
		buf = 1
	}
	s := &Subscription{name: name, ch: make(chan Event, buf), signal: make(chan struct{}, 1)}
	s.C, s.Missed = s.ch, s.signal
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		close(s.ch)
		return s
	}
	b.subs = append(b.subs, s)
	return s
}

// TakeMissed returns one event (Type and Repo only) for each distinct
// type/repo pair dropped since the last call, sorted, and forgets them.
func (s *Subscription) TakeMissed() []Event {
	s.mu.Lock()
	out := make([]Event, 0, len(s.missed))
	for k := range s.missed {
		out = append(out, Event{Type: k.typ, Repo: k.repo})
	}
	s.missed = nil
	s.mu.Unlock()
	slices.SortFunc(out, func(a, b Event) int {
		return cmp.Or(cmp.Compare(a.Repo, b.Repo), cmp.Compare(a.Type, b.Type))
	})
	return out
}

// drop notes that ev didn't fit and signals Missed. It returns the running
// total of drops.
func (s *Subscription) drop(ev Event) uint64 {
	s.mu.Lock()
	if s.missed == nil {
		s.missed = map[missKey]bool{}
	}
	s.missed[missKey{ev.Type, ev.Repo}] = true
	s.dropped++
	n := s.dropped
	s.mu.Unlock()
	select {
	case s.signal <- struct{}{}:
	default: // already signalled and not yet taken
	}
	return n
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
			n := s.drop(ev)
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
