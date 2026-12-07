package gittest

import (
	"sort"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// Encoder is any git object that can encode itself: *object.Commit,
// *object.Tree, *object.Tag, *object.Blob.
type Encoder interface {
	Encode(plumbing.EncodedObject) error
}

// Store encodes o into st and returns its hash. Building the object (author,
// message, parents) is left to the caller, so each test keeps the exact
// object it means to write.
func Store(t testing.TB, st storer.EncodedObjectStorer, o Encoder) plumbing.Hash {
	t.Helper()
	if st == nil || o == nil {
		t.Fatal("gittest.Store: nil storer or object")
	}
	obj := st.NewEncodedObject()
	if err := o.Encode(obj); err != nil {
		t.Fatal(err)
	}
	h, err := st.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Blob stores content as a blob and returns its hash.
func Blob(t testing.TB, st storer.EncodedObjectStorer, content string) plumbing.Hash {
	t.Helper()
	if st == nil {
		t.Fatal("gittest.Blob: nil storer")
	}
	obj := st.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, err := obj.Writer()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	h, err := st.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Tree stores a tree of entries exactly as given (not sorted, so a test can
// write a tree git itself never would) and returns its hash.
func Tree(t testing.TB, st storer.EncodedObjectStorer, entries ...object.TreeEntry) plumbing.Hash {
	t.Helper()
	return Store(t, st, &object.Tree{Entries: entries})
}

// File is one file for Files: its mode and content.
type File struct {
	Mode    filemode.FileMode
	Content string
}

// Files stores files (slash-separated paths) as nested trees in git's entry
// order and returns the root tree's hash. Modes are set explicitly, so they
// don't depend on the host OS.
func Files(t testing.TB, st storer.EncodedObjectStorer, files map[string]File) plumbing.Hash {
	t.Helper()
	blobs := map[string]File{}
	dirs := map[string]map[string]File{}
	for p, f := range files {
		if dir, rest, nested := strings.Cut(p, "/"); nested {
			if dirs[dir] == nil {
				dirs[dir] = map[string]File{}
			}
			dirs[dir][rest] = f
		} else {
			blobs[p] = f
		}
	}
	entries := make([]object.TreeEntry, 0, len(blobs)+len(dirs))
	for name, f := range blobs {
		entries = append(entries, object.TreeEntry{Name: name, Mode: f.Mode, Hash: Blob(t, st, f.Content)})
	}
	for name, sub := range dirs {
		entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: Files(t, st, sub)})
	}
	// Git's order: by name, with directories compared as if they ended in "/".
	key := func(e object.TreeEntry) string {
		if e.Mode == filemode.Dir {
			return e.Name + "/"
		}
		return e.Name
	}
	sort.Slice(entries, func(i, j int) bool { return key(entries[i]) < key(entries[j]) })
	return Tree(t, st, entries...)
}
