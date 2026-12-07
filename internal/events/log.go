package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/indrora/superfund/internal/store"
	"github.com/oklog/ulid/v2"
)

// GlobalLogPolicy reports whether a repo's own events should also appear in
// the global log (the repo's effective global_log setting, §12.2).
type GlobalLogPolicy func(repo string) bool

// Log is the persistent event log in Badger.
type Log struct {
	st        *store.Store
	retention atomic.Int64 // time.Duration; 0 = keep forever
	global    GlobalLogPolicy
	now       func() time.Time
}

// NewLog returns an event log. policy may be nil, meaning repo events never go
// to the global log unless their type is global.
func NewLog(st *store.Store, retention time.Duration, policy GlobalLogPolicy) *Log {
	l := &Log{st: st, global: policy, now: time.Now}
	l.retention.Store(int64(retention))
	return l
}

// SetRetention changes the TTL applied to newly recorded events (config
// reload). Existing events keep the TTL they were written with.
func (l *Log) SetRetention(d time.Duration) { l.retention.Store(int64(d)) }

// Record assigns ev an ID and time if it lacks them and writes it to the
// repo log and/or the global log in one transaction.
func (l *Log) Record(ev *Event) error {
	if ev == nil {
		return errors.New("events: nil event")
	}
	if ev.Time.IsZero() {
		ev.Time = l.now().UTC()
	}
	if ev.ID == "" {
		// ulid.Make is monotonic within a millisecond and safe for concurrent
		// use, so IDs sort in record order.
		ev.ID = ulid.Make().String()
	}
	toGlobal := ev.Global || ev.Repo == "" || (l.global != nil && l.global(ev.Repo))
	ttl := time.Duration(l.retention.Load())

	return l.st.Update(func(t *store.Txn) error {
		if ev.Repo != "" {
			if err := t.Put(store.KeyRepoEvent(ev.Repo, ev.ID), ev, ttl); err != nil {
				return err
			}
		}
		if toGlobal {
			if err := t.Put(store.KeyGlobalEvent(ev.ID), ev, ttl); err != nil {
				return err
			}
		}
		return nil
	})
}

// Query selects events from one log, newest first.
type Query struct {
	Repo   string    // "" = global log
	Type   string    // exact type, or a prefix ending in "." ("repo.")
	Since  time.Time // stop at events older than this (zero = no bound)
	Limit  int       // default 50, max 1000
	Before string    // resume cursor: return events older than this ID
}

// List returns events matching q, newest first, and a cursor for the next
// page ("" when there are no more).
func (l *Log) List(q Query) ([]Event, string, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 1000)

	prefix := store.PrefixGlobalEvent
	keyFor := store.KeyGlobalEvent
	if q.Repo != "" {
		prefix = store.PrefixRepoEvents(q.Repo)
		keyFor = func(id string) []byte { return store.KeyRepoEvent(q.Repo, id) }
	}
	opts := store.ScanOptions{Reverse: true}
	if q.Before != "" {
		if _, err := ulid.ParseStrict(q.Before); err != nil {
			return nil, "", fmt.Errorf("events: bad cursor: %w", err)
		}
		opts.Start = keyFor(q.Before)
	}

	var (
		out  []Event
		more bool
	)
	err := l.st.Scan(prefix, opts, func(_, val []byte) error {
		var ev Event
		if err := json.Unmarshal(val, &ev); err != nil {
			return err
		}
		if !q.Since.IsZero() && ev.Time.Before(q.Since) {
			return store.ErrStop
		}
		if !matchType(q.Type, ev.Type) {
			return nil
		}
		if len(out) == limit {
			more = true
			return store.ErrStop
		}
		out = append(out, ev)
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	next := ""
	if more && len(out) > 0 {
		next = out[len(out)-1].ID
	}
	return out, next, nil
}

func matchType(want, got string) bool {
	switch {
	case want == "":
		return true
	case strings.HasSuffix(want, "."):
		return strings.HasPrefix(got, want)
	default:
		return want == got
	}
}

// MoveRepo moves a repo's own event log to a new name (repo rename). Stored
// events keep the repo name they were recorded under, which is what it was
// called when they happened; only where they're filed changes.
func (l *Log) MoveRepo(oldName, newName string) (int, error) {
	return l.st.MovePrefix(store.PrefixRepoEvents(oldName), store.PrefixRepoEvents(newName))
}

// DropRepo deletes a repo's own event log (used when a trashed repo is
// purged). Entries it put in the global log stay there.
func (l *Log) DropRepo(name string) error {
	return l.st.DropPrefix(store.PrefixRepoEvents(name))
}
