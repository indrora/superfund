package repo

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/indrora/superfund/internal/store"
)

func newManager(t *testing.T) *Manager {
	t.Helper()
	st, err := store.Open("", log.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	m, err := NewManager(t.TempDir(), st, log.New(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestCreateOpenHEAD(t *testing.T) {
	m := newManager(t)
	meta, err := m.Create("thing", CreateOptions{Description: "d"})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Visibility != Public || meta.Created.IsZero() || !meta.ShowInGlobalLog() {
		t.Fatalf("meta = %+v", meta)
	}
	if _, err := m.Create("thing", CreateOptions{}); !errors.Is(err, ErrExists) {
		t.Fatalf("dup create: %v", err)
	}
	if _, err := m.Create("Bad Name", CreateOptions{}); err == nil {
		t.Fatal("invalid name accepted")
	}
	if _, err := m.Open("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("open missing: %v", err)
	}
	r, err := m.Open("thing")
	if err != nil {
		t.Fatal(err)
	}
	if cfg, _ := r.Config(); !cfg.Core.IsBare {
		t.Fatal("repo is not bare")
	}
	head, err := m.HEAD("thing")
	if err != nil || head != plumbing.NewBranchReferenceName("main") {
		t.Fatalf("HEAD = %s, %v", head, err)
	}
	if err := m.SetHEAD("thing", "dev"); err != nil {
		t.Fatal(err)
	}
	if head, _ := m.HEAD("thing"); head != "refs/heads/dev" {
		t.Fatalf("HEAD after set = %s", head)
	}
	if err := m.SetHEAD("thing", "bad..name"); err == nil {
		t.Fatal("bad branch accepted")
	}
}

func TestUpdate(t *testing.T) {
	m := newManager(t)
	if _, err := m.Create("r", CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	meta, err := m.Update("r", func(mt *Meta) error {
		mt.Visibility = Unlisted
		mt.Locked = true
		return nil
	})
	if err != nil || !meta.Locked || meta.ShowInGlobalLog() {
		t.Fatalf("update = %+v %v", meta, err)
	}
	if _, err := m.Update("r", func(mt *Meta) error { mt.Visibility = "secret"; return nil }); err == nil {
		t.Fatal("bad visibility accepted")
	}
	if _, err := m.Update("r", func(mt *Meta) error { mt.Name = "x"; return nil }); err == nil {
		t.Fatal("rename via Update accepted")
	}
	if got, _ := m.Get("r"); !got.Locked || got.Visibility != Unlisted {
		t.Fatalf("persisted = %+v", got)
	}
}

// Descriptions reach admins' terminals and web pages, so control
// characters (escape sequences above all) must never be stored.
func TestDescriptionValidation(t *testing.T) {
	m := newManager(t)
	bad := []string{
		"evil\x1b]0;pwned\x07",
		"two\nlines",
		"csi\u009b2J",
		"bidi‮txt",
		"bad utf8 \xff",
		strings.Repeat("x", MaxDescription+1),
	}
	for _, d := range bad {
		if _, err := m.Create("r", CreateOptions{Description: d}); err == nil {
			t.Fatalf("Create accepted description %q", d)
		}
	}
	if _, err := m.Create("r", CreateOptions{Description: strings.Repeat("é", MaxDescription)}); err != nil {
		t.Fatalf("Create refused a %d-character description: %v", MaxDescription, err)
	}
	for _, d := range bad {
		if _, err := m.Update("r", func(mt *Meta) error { mt.Description = d; return nil }); err == nil {
			t.Fatalf("Update accepted description %q", d)
		}
	}
}

func TestConcurrentCreate(t *testing.T) {
	m := newManager(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for range 8 {
		wg.Go(func() {
			if _, err := m.Create("race", CreateOptions{}); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d creates succeeded, want 1", ok)
	}
}

func TestRename(t *testing.T) {
	m := newManager(t)
	for _, n := range []string{"a", "b"} {
		if _, err := m.Create(n, CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Rename("a", "b"); !errors.Is(err, ErrExists) {
		t.Fatalf("rename onto existing: %v", err)
	}
	if _, err := m.Rename("a", "c"); err != nil {
		t.Fatal(err)
	}
	if m.Exists("a") || !m.Exists("c") {
		t.Fatal("rename did not move meta")
	}
	if _, err := git.PlainOpen(m.Path("c")); err != nil {
		t.Fatalf("renamed repo does not open: %v", err)
	}
}

func TestTrashCycle(t *testing.T) {
	m := newManager(t)
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return clock }

	if _, err := m.Create("junk", CreateOptions{Description: "keep me"}); err != nil {
		t.Fatal(err)
	}
	e1, err := m.Delete("junk", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if m.Exists("junk") {
		t.Fatal("still exists after delete")
	}
	// The name is free again immediately, and a second delete in the same
	// second gets a distinct trash id.
	if _, err := m.Create("junk", CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	e2, err := m.Delete("junk", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if e1.ID == e2.ID {
		t.Fatalf("trash ids collide: %s", e1.ID)
	}

	if _, err := m.Create("junk", CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Restore(e1.ID, ""); !errors.Is(err, ErrExists) {
		t.Fatalf("restore over live name: %v", err)
	}
	meta, err := m.Restore(e1.ID, "junk-restored")
	if err != nil {
		t.Fatal(err)
	}
	if meta.Description != "keep me" || meta.Name != "junk-restored" {
		t.Fatalf("restored meta = %+v", meta)
	}

	clock = clock.Add(8 * 24 * time.Hour)
	purged, err := m.PurgeExpired(7 * 24 * time.Hour)
	if err != nil || len(purged) != 1 || purged[0].ID != e2.ID {
		t.Fatalf("purged = %+v %v", purged, err)
	}
	if _, err := os.Stat(m.trashPath(e2.ID)); !os.IsNotExist(err) {
		t.Fatal("purged dir still on disk")
	}
	if tr, _ := m.Trash(); len(tr) != 0 {
		t.Fatalf("trash not empty: %+v", tr)
	}
}

func TestReconcile(t *testing.T) {
	m := newManager(t)
	// A repo copied in by hand, a junk dir, and a mirror clash.
	if _, err := git.PlainInit(m.Path("handmade"), true); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(m.reposDir, "Bad Name.git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create("ghost", CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(m.Path("ghost")); err != nil {
		t.Fatal(err)
	}

	rep, err := m.Reconcile([]string{"upstream"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.Adopted, []string{"handmade"}) ||
		!slices.Equal(rep.DroppedMeta, []string{"ghost"}) ||
		!slices.Equal(rep.CreatedMirrors, []string{"upstream"}) ||
		len(rep.Skipped) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if meta, _ := m.Get("upstream"); !meta.Mirror {
		t.Fatal("mirror not marked")
	}

	// Second run is a no-op; dropping the mirror from config leaves it
	// read-only and reported.
	rep, err = m.Reconcile(nil)
	if err != nil || len(rep.Adopted)+len(rep.CreatedMirrors)+len(rep.DroppedMeta) != 0 ||
		!slices.Equal(rep.OrphanMirrors, []string{"upstream"}) {
		t.Fatalf("second run = %+v %v", rep, err)
	}

	// Configuring a mirror whose name a normal repo already uses fails.
	if _, err := m.Reconcile([]string{"handmade"}); err == nil {
		t.Fatal("mirror/normal clash should fail")
	}
}

// RemoveIfEmptyLocked removes a repo with no refs, metadata and directory
// both, and leaves one with a ref alone.
func TestRemoveIfEmpty(t *testing.T) {
	m := newManager(t)
	for _, n := range []string{"empty", "full"} {
		if _, err := m.Create(n, CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	r, err := m.Open("full")
	if err != nil {
		t.Fatal(err)
	}
	ref := plumbing.NewHashReference("refs/tags/x", plumbing.NewHash("1111111111111111111111111111111111111111"))
	if err := r.Storer.SetReference(ref); err != nil {
		t.Fatal(err)
	}

	if removed, err := m.RemoveIfEmptyLocked("full"); err != nil || removed {
		t.Fatalf("full: removed=%v err=%v", removed, err)
	}
	if _, err := m.Get("full"); err != nil {
		t.Fatalf("full lost its metadata: %v", err)
	}

	if removed, err := m.RemoveIfEmptyLocked("empty"); err != nil || !removed {
		t.Fatalf("empty: removed=%v err=%v", removed, err)
	}
	if _, err := m.Get("empty"); !errors.Is(err, ErrNotFound) {
		t.Errorf("empty still has metadata: %v", err)
	}
	if _, err := os.Stat(m.Path("empty")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("empty still has a directory: %v", err)
	}
	// The name is free again.
	if _, err := m.Create("empty", CreateOptions{}); err != nil {
		t.Errorf("recreate: %v", err)
	}
}

// TestQuarantineMoveIntoGone: moving a push's objects into a repository that
// was deleted (or renamed) since must fail, not make its directory again.
func TestQuarantineMoveIntoGone(t *testing.T) {
	m := newManager(t)
	if _, err := m.Create("proj", CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	q, err := m.NewQuarantine()
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	obj := q.Storer.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, _ := obj.Writer()
	_, _ = w.Write([]byte("hello\n"))
	_ = w.Close()
	if _, err := q.Storer.SetEncodedObject(obj); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Delete("proj", "test"); err != nil {
		t.Fatal(err)
	}

	if err := q.MoveInto(m, "proj"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("MoveInto a deleted repo: %v, want ErrNotFound", err)
	}
	if _, err := os.Stat(m.Path("proj")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("MoveInto made the deleted repo's directory again: %v", err)
	}
}

// TestSameRepo: a repo made again under the same name is not the same repo,
// even within one tick of a coarse clock; a renamed one keeps its identity.
func TestSameRepo(t *testing.T) {
	m := newManager(t)
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	m.now = func() time.Time { return fixed }
	a, err := m.Create("proj", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Delete("proj", "test"); err != nil {
		t.Fatal(err)
	}
	b, err := m.Create("proj", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if a.SameRepo(b) {
		t.Error("a repo made again in the same instant counts as the same repo")
	}
	moved, err := m.Rename("proj", "other")
	if err != nil {
		t.Fatal(err)
	}
	if moved.Instance != b.Instance || moved.Instance == "" {
		t.Errorf("rename changed the instance: %q -> %q", b.Instance, moved.Instance)
	}
}
