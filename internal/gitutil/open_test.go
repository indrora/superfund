package gitutil

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/indrora/superfund/internal/gitutil/gittest"
)

// TestSnapshotSeesLateObjects: a snapshot that has already read objects
// (so its pack list is fixed) still reads objects that landed afterwards,
// in a new pack or loose, since a ref read live may point at them; and a
// real miss is still a miss.
func TestSnapshotSeesLateObjects(t *testing.T) {
	dir := t.TempDir()
	if _, err := git.PlainInit(dir, true); err != nil {
		t.Fatal(err)
	}
	writer, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	src := memory.NewStorage()
	n := 0
	// newCommit makes a one-file commit in src: commit, tree, blob.
	newCommit := func() []plumbing.Hash {
		n++
		b := gittest.Blob(t, src, fmt.Sprintf("content %d\n", n))
		tr := gittest.Store(t, src, &object.Tree{Entries: []object.TreeEntry{{Name: "f", Mode: filemode.Regular, Hash: b}}})
		sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(int64(1000+n), 0)}
		c := gittest.Store(t, src, &object.Commit{Author: sig, Committer: sig, Message: "c\n", TreeHash: tr})
		return []plumbing.Hash{c, tr, b}
	}
	// packInto stores objs in the repo as one new pack, as a push does.
	packInto := func(objs []plumbing.Hash) {
		t.Helper()
		pw, ok := writer.Storer.(storer.PackfileWriter)
		if !ok {
			t.Fatal("storage can't write packs")
		}
		w, err := pw.PackfileWriter()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := packfile.NewEncoder(w, src, false).Encode(objs, 10); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}

	first := newCommit()
	packInto(first)
	snap, closeSnap, err := OpenSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSnap()
	if _, err := snap.CommitObject(first[0]); err != nil {
		t.Fatal(err)
	}

	// A push lands as a new pack.
	second := newCommit()
	packInto(second)
	if c, err := snap.CommitObject(second[0]); err != nil {
		t.Errorf("object in a pack written after the snapshot's first read: %v", err)
	} else if _, err := c.Tree(); err != nil {
		t.Errorf("its tree: %v", err)
	}
	// Loose objects too.
	third := newCommit()
	for _, h := range third {
		o, err := src.EncodedObject(plumbing.AnyObject, h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Storer.SetEncodedObject(o); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := snap.CommitObject(third[0]); err != nil {
		t.Errorf("loose object written after the snapshot's first read: %v", err)
	}
	// Something nobody wrote is still not found.
	if _, err := snap.CommitObject(plumbing.NewHash("1111111111111111111111111111111111111111")); !errors.Is(err, plumbing.ErrObjectNotFound) {
		t.Errorf("missing object: %v", err)
	}
}
