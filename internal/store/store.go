// Package store wraps BadgerDB with the small set of operations Superfund
// needs: JSON get/put (optionally with a TTL), ordered prefix scans, counters,
// and prefix drops. The keyspace itself is documented in DESIGN.md §5.2 and
// built by the helpers in keyspace.go.
//
// Most of what lives here is cache and can be dropped at any time; the event
// log and repo metadata are the exceptions.
package store

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"charm.land/log/v2"
	"github.com/dgraph-io/badger/v4"
)

// SchemaVersion is the on-disk layout this binary understands. Bump it and add
// a migration in migrate() when the keyspace changes incompatibly.
const SchemaVersion uint32 = 1

// ErrNotFound is returned by Get when a key is absent.
var ErrNotFound = errors.New("store: not found")

// Store is an open Badger database.
type Store struct {
	db  *badger.DB
	log *log.Logger
}

// Open opens (creating if needed) the database in dir and checks its schema
// version. An empty dir opens an in-memory database, for tests.
func Open(dir string, logger *log.Logger) (*Store, error) {
	if logger == nil {
		logger = log.Default()
	}
	opts := badger.DefaultOptions(dir).WithLogger(badgerLogger{logger.WithPrefix("badger")})
	if dir == "" {
		opts = opts.WithInMemory(true)
	}
	db, err := badger.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", dir, err)
	}
	s := &Store{db: db, log: logger}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// migrate stamps a new database with SchemaVersion, and refuses to open one
// written by a newer binary.
func (s *Store) migrate() error {
	var have uint32
	err := s.db.Update(func(txn *badger.Txn) error {
		item, err := txn.Get(KeySchemaVersion)
		if errors.Is(err, badger.ErrKeyNotFound) {
			have = SchemaVersion
			return txn.Set(KeySchemaVersion, binary.BigEndian.AppendUint32(nil, SchemaVersion))
		}
		if err != nil {
			return err
		}
		return item.Value(func(v []byte) error {
			if len(v) != 4 {
				return fmt.Errorf("store: corrupt schema version (%d bytes)", len(v))
			}
			have = binary.BigEndian.Uint32(v)
			return nil
		})
	})
	if err != nil {
		return err
	}
	switch {
	case have > SchemaVersion:
		return fmt.Errorf("store: database schema v%d is newer than this binary (v%d)", have, SchemaVersion)
	case have < SchemaVersion:
		// No migrations exist yet; v1 is the first schema.
		return fmt.Errorf("store: no migration from schema v%d to v%d", have, SchemaVersion)
	}
	return nil
}

// Get loads key into v (JSON). It returns ErrNotFound if the key is absent.
func (s *Store) Get(key []byte, v any) error {
	return s.db.View(func(txn *badger.Txn) error { return getJSON(txn, key, v) })
}

// Put stores v (JSON) at key. A ttl of 0 means no expiry.
func (s *Store) Put(key []byte, v any, ttl time.Duration) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("store: marshal %q: %w", key, err)
	}
	return s.db.Update(func(txn *badger.Txn) error { return setRaw(txn, key, b, ttl) })
}

// Delete removes key. Deleting an absent key is not an error.
func (s *Store) Delete(key []byte) error {
	return s.db.Update(func(txn *badger.Txn) error { return txn.Delete(key) })
}

// Update runs fn in a read-write transaction, retrying on conflict.
func (s *Store) Update(fn func(*Txn) error) error {
	for attempt := 0; ; attempt++ {
		err := s.db.Update(func(txn *badger.Txn) error { return fn(&Txn{txn}) })
		if errors.Is(err, badger.ErrConflict) && attempt < 10 {
			continue
		}
		return err
	}
}

// View runs fn in a read-only transaction.
func (s *Store) View(fn func(*Txn) error) error {
	return s.db.View(func(txn *badger.Txn) error { return fn(&Txn{txn}) })
}

// Incr atomically adds one to the uint64 counter at key and returns the new
// value. A missing counter starts at zero.
func (s *Store) Incr(key []byte) (uint64, error) {
	var n uint64
	err := s.Update(func(t *Txn) error {
		var err error
		n, err = t.Counter(key)
		if err != nil {
			return err
		}
		n++
		return t.txn.Set(key, binary.BigEndian.AppendUint64(nil, n))
	})
	return n, err
}

// Counter reads the uint64 counter at key (zero if missing).
func (s *Store) Counter(key []byte) (uint64, error) {
	var n uint64
	err := s.View(func(t *Txn) error {
		var err error
		n, err = t.Counter(key)
		return err
	})
	return n, err
}

// ScanOptions controls Scan.
type ScanOptions struct {
	Reverse bool   // newest/largest key first
	Limit   int    // 0 = no limit
	Start   []byte // exclusive bound to resume after (a key previously returned)
}

// Scan calls fn for each key under prefix, in key order (or reverse). fn gets
// the key and the raw JSON value, both only valid during the call. Returning
// ErrStop from fn ends the scan without error.
func (s *Store) Scan(prefix []byte, opts ScanOptions, fn func(key, val []byte) error) error {
	return s.db.View(func(txn *badger.Txn) error {
		io := badger.DefaultIteratorOptions
		io.Prefix = prefix
		io.Reverse = opts.Reverse
		it := txn.NewIterator(io)
		defer it.Close()

		seek := prefix
		if opts.Reverse {
			// In reverse mode Seek finds the largest key <= seek, so seek past
			// every key with this prefix.
			seek = append(append([]byte{}, prefix...), 0xFF, 0xFF, 0xFF, 0xFF)
		}
		if opts.Start != nil {
			seek = opts.Start
		}
		n := 0
		for it.Seek(seek); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()
			k := item.Key()
			if opts.Start != nil && string(k) == string(opts.Start) {
				continue // Start is exclusive
			}
			err := item.Value(func(v []byte) error { return fn(k, v) })
			if errors.Is(err, ErrStop) {
				return nil
			}
			if err != nil {
				return err
			}
			n++
			if opts.Limit > 0 && n >= opts.Limit {
				return nil
			}
		}
		return nil
	})
}

// ErrStop can be returned from a Scan callback to stop early.
var ErrStop = errors.New("store: stop scan")

// DropPrefix deletes every key under each prefix.
func (s *Store) DropPrefix(prefixes ...[]byte) error {
	if len(prefixes) == 0 {
		return nil
	}
	return s.db.DropPrefix(prefixes...)
}

// moveBatch is the most entries MovePrefix moves per transaction. Large
// values can still make a batch too big for Badger, so MovePrefix halves the
// batch until it fits.
const moveBatch = 500

// MovePrefix moves every key under from to the same suffix under to, keeping
// each entry's expiry time, and returns how many entries moved. It works in
// batches, so a crash part-way leaves some entries moved and some not, but
// none lost or duplicated.
func (s *Store) MovePrefix(from, to []byte) (int, error) {
	if string(from) == string(to) {
		return 0, nil
	}
	type kv struct {
		key, val  []byte
		expiresAt uint64
	}
	moved, limit := 0, moveBatch
	for {
		var batch []kv
		err := s.db.View(func(txn *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.Prefix = from
			it := txn.NewIterator(opts)
			defer it.Close()
			for it.Seek(from); it.ValidForPrefix(from) && len(batch) < limit; it.Next() {
				item := it.Item()
				v, err := item.ValueCopy(nil)
				if err != nil {
					return err
				}
				batch = append(batch, kv{item.KeyCopy(nil), v, item.ExpiresAt()})
			}
			return nil
		})
		if err != nil || len(batch) == 0 {
			return moved, err
		}
		// Each entry's set and delete must land in the same transaction, or
		// a crash could leave it under both prefixes. So rather than letting
		// Badger split the work, shrink the batch while it's too big; the
		// rest is picked up by the next read. A lone entry too big to move
		// fails with ErrTxnTooBig.
		for {
			err = s.Update(func(t *Txn) error {
				for _, e := range batch {
					newKey := append(append([]byte{}, to...), e.key[len(from):]...)
					ent := badger.NewEntry(newKey, e.val)
					ent.ExpiresAt = e.expiresAt
					if err := t.txn.SetEntry(ent); err != nil {
						return err
					}
					if err := t.txn.Delete(e.key); err != nil {
						return err
					}
				}
				return nil
			})
			if !errors.Is(err, badger.ErrTxnTooBig) || len(batch) == 1 {
				break
			}
			batch = batch[:len(batch)/2]
			limit = len(batch)
		}
		if err != nil {
			return moved, err
		}
		moved += len(batch)
	}
}

// RunGC reclaims value-log space every interval until ctx is done. Badger
// never does this on its own.
func (s *Store) RunGC(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// Keep collecting while each pass frees something.
			for {
				err := s.db.RunValueLogGC(0.5)
				if err != nil {
					if !errors.Is(err, badger.ErrNoRewrite) && !errors.Is(err, badger.ErrRejected) {
						s.log.Warn("value log GC failed", "err", err)
					}
					break
				}
			}
		}
	}
}

// Txn is a transaction handed to Update/View callbacks.
type Txn struct{ txn *badger.Txn }

// Get loads key into v (JSON), or returns ErrNotFound.
func (t *Txn) Get(key []byte, v any) error { return getJSON(t.txn, key, v) }

// Put stores v (JSON) at key with an optional TTL.
func (t *Txn) Put(key []byte, v any, ttl time.Duration) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("store: marshal %q: %w", key, err)
	}
	return setRaw(t.txn, key, b, ttl)
}

// Delete removes key.
func (t *Txn) Delete(key []byte) error { return t.txn.Delete(key) }

// Exists reports whether key is present.
func (t *Txn) Exists(key []byte) (bool, error) {
	_, err := t.txn.Get(key)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Counter reads the uint64 counter at key (zero if missing).
func (t *Txn) Counter(key []byte) (uint64, error) {
	item, err := t.txn.Get(key)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var n uint64
	err = item.Value(func(v []byte) error {
		if len(v) != 8 {
			return fmt.Errorf("store: counter %q has %d bytes", key, len(v))
		}
		n = binary.BigEndian.Uint64(v)
		return nil
	})
	return n, err
}

func getJSON(txn *badger.Txn, key []byte, v any) error {
	item, err := txn.Get(key)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return item.Value(func(b []byte) error {
		if err := json.Unmarshal(b, v); err != nil {
			return fmt.Errorf("store: decode %q: %w", key, err)
		}
		return nil
	})
}

func setRaw(txn *badger.Txn, key, val []byte, ttl time.Duration) error {
	e := badger.NewEntry(key, val)
	if ttl > 0 {
		e = e.WithTTL(ttl)
	}
	return txn.SetEntry(e)
}

// badgerLogger adapts charm log to Badger's Logger interface. Badger is chatty
// at info level, so its info messages are logged at debug. Its formats end in
// a newline, which charm log adds itself.
type badgerLogger struct{ l *log.Logger }

func (b badgerLogger) Errorf(f string, a ...any)   { b.l.Errorf(strings.TrimRight(f, "\n"), a...) }
func (b badgerLogger) Warningf(f string, a ...any) { b.l.Warnf(strings.TrimRight(f, "\n"), a...) }
func (b badgerLogger) Infof(f string, a ...any)    { b.l.Debugf(strings.TrimRight(f, "\n"), a...) }
func (b badgerLogger) Debugf(f string, a ...any)   { b.l.Debugf(strings.TrimRight(f, "\n"), a...) }
