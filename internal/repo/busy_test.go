package repo

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// seedPacked creates repo name holding one commit, stored only in a pack
// file (so reading it opens the pack, as reading a real repo does), with
// refs/heads/main pointing at it unless withRef is false.
func seedPacked(t *testing.T, m *Manager, name string, withRef bool) plumbing.Hash {
	t.Helper()
	if _, err := m.Create(name, CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	r, err := m.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	encode := func(o interface {
		Encode(plumbing.EncodedObject) error
	}) plumbing.Hash {
		eo := r.Storer.NewEncodedObject()
		if err := o.Encode(eo); err != nil {
			t.Fatal(err)
		}
		h, err := r.Storer.SetEncodedObject(eo)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	sig := object.Signature{Name: "a", Email: "a@example.com", When: time.Unix(1, 0)}
	commit := encode(&object.Commit{Author: sig, Committer: sig, Message: "m", TreeHash: encode(&object.Tree{})})
	ref := plumbing.NewHashReference("refs/heads/main", commit)
	if err := r.Storer.SetReference(ref); err != nil {
		t.Fatal(err)
	}
	// RepackObjects packs what refs reach but leaves the loose copies;
	// remove them so reads have to go through the pack.
	if err := r.RepackObjects(&git.RepackConfig{}); err != nil {
		t.Fatal(err)
	}
	loose, err := filepath.Glob(filepath.Join(m.Path(name), "objects", "??"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range loose {
		if err := os.RemoveAll(d); err != nil {
			t.Fatal(err)
		}
	}
	if !withRef {
		if err := r.Storer.RemoveReference(ref.Name()); err != nil {
			t.Fatal(err)
		}
	}
	return commit
}

// openReader opens name with OpenRead and reads h, which leaves its pack
// file open until the returned close runs (at the latest, at cleanup).
func openReader(t *testing.T, m *Manager, name string, h plumbing.Hash) (close func()) {
	t.Helper()
	r, closeRepo, err := m.OpenRead(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.CommitObject(h); err != nil {
		closeRepo()
		t.Fatal(err)
	}
	var closed atomic.Bool
	close = func() {
		if closed.CompareAndSwap(false, true) {
			_ = closeRepo()
		}
	}
	t.Cleanup(close)
	return close
}

// moves are the operations that rename a repo directory away; each fails
// unless the repo was moved.
var moves = []struct {
	name    string
	withRef bool // RemoveIfEmptyLocked only removes a repo without refs
	do      func(m *Manager, name string) error
}{
	{"delete", true, func(m *Manager, name string) error { _, err := m.Delete(name, "me"); return err }},
	{"rename", true, func(m *Manager, name string) error { _, err := m.Rename(name, name+"-new"); return err }},
	{"remove-empty", false, func(m *Manager, name string) error {
		removed, err := m.RemoveIfEmptyLocked(name)
		if err == nil && !removed {
			err = errors.New("not removed")
		}
		return err
	}},
}

// A reader that closes within the wait doesn't make a delete, rename or
// removal fail. On Windows the open pack file blocks the rename until then.
func TestMoveWaitsForReaders(t *testing.T) {
	for _, mv := range moves {
		t.Run(mv.name, func(t *testing.T) {
			m := newManager(t)
			m.busyWait = 10 * time.Second
			h := seedPacked(t, m, "x", mv.withRef)
			closeReader := openReader(t, m, "x", h)
			timer := time.AfterFunc(300*time.Millisecond, closeReader)
			defer timer.Stop()
			if err := mv.do(m, "x"); err != nil {
				t.Fatalf("%s with a reader open: %v", mv.name, err)
			}
			if m.Exists("x") {
				t.Fatal("x still exists")
			}
			if _, err := os.Stat(m.Path("x")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("x's directory is still there: %v", err)
			}
		})
	}
}

// A reader that outlives the wait makes the move fail with ErrInUse and
// leaves the repo whole (Windows); elsewhere the move just succeeds.
func TestMoveGivesUpOnLongReader(t *testing.T) {
	for _, mv := range moves {
		t.Run(mv.name, func(t *testing.T) {
			m := newManager(t)
			m.busyWait = 200 * time.Millisecond
			h := seedPacked(t, m, "x", mv.withRef)
			openReader(t, m, "x", h)
			err := mv.do(m, "x")
			if runtime.GOOS != "windows" {
				if err != nil {
					t.Fatalf("%s with a reader open: %v", mv.name, err)
				}
				return
			}
			if !errors.Is(err, ErrInUse) {
				t.Fatalf("%s with a reader open: err = %v, want ErrInUse", mv.name, err)
			}
			assertIntact(t, m, "x")
		})
	}
}

func assertIntact(t *testing.T, m *Manager, name string) {
	t.Helper()
	if !m.Exists(name) {
		t.Fatalf("%s lost its metadata", name)
	}
	if _, err := os.Stat(filepath.Join(m.Path(name), "HEAD")); err != nil {
		t.Fatalf("%s lost its directory: %v", name, err)
	}
	if m.drain.active(name) {
		t.Fatalf("%s is still marked draining", name)
	}
	// It is readable again once the move gave up.
	_, closeRepo, err := m.OpenRead(name)
	if err != nil {
		t.Fatalf("OpenRead after the move gave up: %v", err)
	}
	_ = closeRepo()
}

// errHeld stands in for Windows' "Access is denied" so the waiting logic is
// checked on every OS.
var errHeld = errors.New("held open")

// fakeHeld makes m's renames of name's directory fail with errHeld while
// *held is set, the way open files make them fail on Windows.
func fakeHeld(m *Manager, name string, held *atomic.Bool) {
	src := m.Path(name)
	m.rename = func(from, to string) error {
		if from == src && held.Load() {
			return errHeld
		}
		return os.Rename(from, to)
	}
	m.busy = func(err error) bool { return errors.Is(err, errHeld) }
}

func TestMoveDrainsReaders(t *testing.T) {
	for _, mv := range moves {
		t.Run(mv.name, func(t *testing.T) {
			m := newManager(t)
			m.busyWait = 10 * time.Second
			seedPacked(t, m, "x", mv.withRef)
			var held atomic.Bool
			held.Store(true)
			fakeHeld(m, "x", &held)

			// While the move waits, new readers are turned away; once the
			// held reader lets go, the move completes.
			var openErr error
			go func() {
				deadline := time.Now().Add(5 * time.Second)
				for !m.drain.active("x") && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				_, _, openErr = m.OpenRead("x")
				held.Store(false)
			}()
			if err := mv.do(m, "x"); err != nil {
				t.Fatalf("%s: %v", mv.name, err)
			}
			if !errors.Is(openErr, ErrInUse) {
				t.Errorf("OpenRead while draining: %v, want ErrInUse", openErr)
			}
			if m.Exists("x") || m.drain.active("x") {
				t.Errorf("after %s: exists=%v draining=%v", mv.name, m.Exists("x"), m.drain.active("x"))
			}
		})
	}
}

func TestMoveTimesOut(t *testing.T) {
	for _, mv := range moves {
		t.Run(mv.name, func(t *testing.T) {
			m := newManager(t)
			m.busyWait = 100 * time.Millisecond
			seedPacked(t, m, "x", mv.withRef)
			var held atomic.Bool
			held.Store(true)
			fakeHeld(m, "x", &held)
			start := time.Now()
			if err := mv.do(m, "x"); !errors.Is(err, ErrInUse) {
				t.Fatalf("%s: err = %v, want ErrInUse", mv.name, err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("gave up after %v; the wait is 100ms", d)
			}
			assertIntact(t, m, "x")
		})
	}
}

// A rename error that open files don't explain is returned at once.
func TestMoveOtherErrorNoWait(t *testing.T) {
	m := newManager(t)
	m.busyWait = time.Hour
	seedPacked(t, m, "x", true)
	boom := errors.New("boom")
	m.rename = func(string, string) error { return boom }
	if _, err := m.Delete("x", "me"); !errors.Is(err, boom) || errors.Is(err, ErrInUse) {
		t.Fatalf("delete: %v", err)
	}
	if !m.Exists("x") {
		t.Fatal("x lost its metadata")
	}
}

// ErrInUse reaches pushers and admins, so the error a move gives up with
// must not carry the OS error, which names server paths.
func TestMoveInUseErrorHasNoPath(t *testing.T) {
	for _, mv := range moves {
		t.Run(mv.name, func(t *testing.T) {
			m := newManager(t)
			m.busyWait = 0
			seedPacked(t, m, "x", mv.withRef)
			src := m.Path("x")
			m.rename = func(from, to string) error {
				return &os.LinkError{Op: "rename", Old: from, New: to, Err: errHeld}
			}
			m.busy = func(err error) bool { return errors.Is(err, errHeld) }
			err := mv.do(m, "x")
			if !errors.Is(err, ErrInUse) {
				t.Fatalf("%s: err = %v, want ErrInUse", mv.name, err)
			}
			if msg := err.Error(); strings.Contains(msg, src) || strings.Contains(msg, m.Root()) {
				t.Errorf("%s: error %q names a server path", mv.name, msg)
			}
		})
	}
}
