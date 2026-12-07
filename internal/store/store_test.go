package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/dgraph-io/badger/v4"
)

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir, log.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type rec struct {
	A string
	B int
}

func TestGetPutDelete(t *testing.T) {
	s := open(t, "")
	defer s.Close()

	var r rec
	if err := s.Get([]byte("x"), &r); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if err := s.Put([]byte("x"), rec{"a", 1}, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Get([]byte("x"), &r); err != nil || r != (rec{"a", 1}) {
		t.Fatalf("got %+v %v", r, err)
	}
	if err := s.Delete([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := s.Get([]byte("x"), &r); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

func TestScan(t *testing.T) {
	s := open(t, "")
	defer s.Close()
	for _, k := range []string{"p/a", "p/b", "p/c", "pz", "q/a"} {
		if err := s.Put([]byte(k), k, 0); err != nil {
			t.Fatal(err)
		}
	}
	collect := func(o ScanOptions) string {
		var out []string
		if err := s.Scan([]byte("p/"), o, func(k, _ []byte) error {
			out = append(out, string(k))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return strings.Join(out, ",")
	}
	if got := collect(ScanOptions{}); got != "p/a,p/b,p/c" {
		t.Errorf("forward = %s", got)
	}
	if got := collect(ScanOptions{Reverse: true}); got != "p/c,p/b,p/a" {
		t.Errorf("reverse = %s", got)
	}
	if got := collect(ScanOptions{Reverse: true, Limit: 2}); got != "p/c,p/b" {
		t.Errorf("limit = %s", got)
	}
	if got := collect(ScanOptions{Reverse: true, Start: []byte("p/c")}); got != "p/b,p/a" {
		t.Errorf("reverse from = %s", got)
	}
	if got := collect(ScanOptions{Start: []byte("p/a")}); got != "p/b,p/c" {
		t.Errorf("forward from = %s", got)
	}
}

func TestIncrAndDropPrefix(t *testing.T) {
	s := open(t, "")
	defer s.Close()
	for i := uint64(1); i <= 3; i++ {
		n, err := s.Incr(KeyRefGen("r"))
		if err != nil || n != i {
			t.Fatalf("incr = %d %v", n, err)
		}
	}
	if err := s.Put([]byte("cache/c/r/x"), 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.DropPrefix(PrefixRepoCache("r")...); err != nil {
		t.Fatal(err)
	}
	var v int
	if err := s.Get([]byte("cache/c/r/x"), &v); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after drop: %v", err)
	}
	if n, _ := s.Counter(KeyRefGen("r")); n != 3 {
		t.Fatalf("counter = %d", n)
	}
}

func TestTTL(t *testing.T) {
	s := open(t, "")
	defer s.Close()
	// Put hands the TTL to Badger (whose expiry it then is); 0 means none.
	// Checked through the entry's expiry rather than by waiting it out.
	start := time.Now()
	if err := s.Put([]byte("t"), 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := s.Put([]byte("forever"), 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(func(tx *Txn) error { return tx.Put([]byte("tx"), 1, time.Hour) }); err != nil {
		t.Fatal(err)
	}
	if err := s.View(func(tx *Txn) error {
		for key, ttl := range map[string]time.Duration{"t": time.Hour, "tx": time.Hour, "forever": 0} {
			item, err := tx.txn.Get([]byte(key))
			if err != nil {
				return err
			}
			got := item.ExpiresAt()
			switch {
			case ttl == 0 && got != 0:
				t.Errorf("%s: expires at %d, want never", key, got)
			case ttl != 0 && (got < uint64(start.Add(ttl).Unix()) || got > uint64(time.Now().Add(ttl).Unix()+1)):
				t.Errorf("%s: expires at %d, want about %d", key, got, start.Add(ttl).Unix())
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSchemaVersion(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	// Pretend a newer binary wrote this database.
	if err := s.db.Update(func(txn *badger.Txn) error {
		return txn.Set(KeySchemaVersion, binary.BigEndian.AppendUint32(nil, SchemaVersion+1))
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(dir, log.New(io.Discard)); err == nil {
		s.Close()
		t.Fatal("opening a newer schema should fail")
	}
}

func TestMovePrefix(t *testing.T) {
	s := open(t, "")
	defer s.Close()
	// More than one batch, plus a neighbour that must not move.
	for i := range moveBatch + 3 {
		if err := s.Put(fmt.Appendf(nil, "ev/r/old/%04d", i), i, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Put([]byte("ev/r/older/x"), 1, 0); err != nil {
		t.Fatal(err)
	}
	n, err := s.MovePrefix(PrefixRepoEvents("old"), PrefixRepoEvents("new"))
	if err != nil || n != moveBatch+3 {
		t.Fatalf("moved %d, %v", n, err)
	}
	var v int
	if err := s.Get([]byte("ev/r/new/0007"), &v); err != nil || v != 7 {
		t.Fatalf("moved value = %d, %v", v, err)
	}
	if err := s.Get([]byte("ev/r/old/0007"), &v); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old key still there: %v", err)
	}
	if err := s.Get([]byte("ev/r/older/x"), &v); err != nil {
		t.Fatalf("neighbour moved: %v", err)
	}
	// Expiry is kept.
	if err := s.View(func(tx *Txn) error {
		item, err := tx.txn.Get([]byte("ev/r/new/0000"))
		if err != nil {
			return err
		}
		if item.ExpiresAt() == 0 {
			t.Error("TTL lost in move")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestMovePrefixLargeValues moves more bytes than fit in one Badger
// transaction (about 10MB with default options), as a repo rename does when
// its event log holds hook events with large output.
func TestMovePrefixLargeValues(t *testing.T) {
	s := open(t, "")
	defer s.Close()
	big := strings.Repeat("x", 64<<10)
	const n = 300 // ~19MB in all, fewer than moveBatch entries
	for i := range n {
		if err := s.Put(fmt.Appendf(nil, "ev/r/old/%04d", i), big, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	moved, err := s.MovePrefix(PrefixRepoEvents("old"), PrefixRepoEvents("new"))
	if err != nil || moved != n {
		t.Fatalf("moved %d, %v", moved, err)
	}
	var v string
	if err := s.Get(fmt.Appendf(nil, "ev/r/new/%04d", n-1), &v); err != nil || v != big {
		t.Fatalf("last value not moved intact: len %d, %v", len(v), err)
	}
	left := 0
	if err := s.Scan(PrefixRepoEvents("old"), ScanOptions{}, func(_, _ []byte) error { left++; return nil }); err != nil || left != 0 {
		t.Fatalf("%d entries left under the old prefix, %v", left, err)
	}
}

func TestKeyspacePrefixesDontOverlap(t *testing.T) {
	if strings.HasPrefix(string(KeyRepoEvent("foobar", "1")), string(PrefixRepoEvents("foo"))) {
		t.Fatal("repo event prefix for foo matches foobar")
	}
}
