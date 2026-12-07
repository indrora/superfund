package gitproto

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
)

// blob stores a blob and returns its id.
func blob(t *testing.T, st *memory.Storage, content string) plumbing.Hash {
	t.Helper()
	o := st.NewEncodedObject()
	o.SetType(plumbing.BlobObject)
	w, _ := o.Writer()
	_, _ = w.Write([]byte(content))
	_ = w.Close()
	h, err := st.SetEncodedObject(o)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestApplyCommand(t *testing.T) {
	st := memory.NewStorage()
	a, b, c := blob(t, st, "a"), blob(t, st, "b"), blob(t, st, "c")
	ref := plumbing.ReferenceName("refs/tags/x")
	zero := plumbing.ZeroHash

	steps := []struct {
		cmd  Command
		want string // "" = success, else substring of the error
	}{
		{Command{zero, a, ref}, ""},
		{Command{zero, b, ref}, "already exists"},
		{Command{c, b, ref}, "stale info"}, // someone else moved it
		{Command{a, b, ref}, ""},
		{Command{a, zero, ref}, "stale info"},
		{Command{b, plumbing.NewHash(strings.Repeat("1", 40)), ref}, "missing object"},
		{Command{b, zero, ref}, ""},
		{Command{b, zero, ref}, "no such ref"},
		{Command{a, b, "refs/heads/nope"}, "no such ref"},
	}
	for i, s := range steps {
		err := applyCommand(st, s.cmd)
		switch {
		case s.want == "" && err != nil:
			t.Fatalf("step %d: unexpected error %v", i, err)
		case s.want != "" && (err == nil || !strings.Contains(err.Error(), s.want)):
			t.Fatalf("step %d: error %v, want %q", i, err, s.want)
		}
	}
}

func TestIsAncestor(t *testing.T) {
	st := memory.NewStorage()
	n := 0
	mk := func(parents ...plumbing.Hash) plumbing.Hash {
		n++ // distinct messages, or identical commits would share a hash
		c := &object.Commit{
			Message:      fmt.Sprintf("commit %d", n),
			TreeHash:     plumbing.ZeroHash,
			ParentHashes: parents,
		}
		o := st.NewEncodedObject()
		if err := c.Encode(o); err != nil {
			t.Fatal(err)
		}
		h, err := st.SetEncodedObject(o)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	root := mk()
	left := mk(root)
	right := mk(root)
	merge := mk(left, right)

	ctx := context.Background()
	for _, tc := range []struct {
		old, new plumbing.Hash
		ancestor bool
	}{
		{root, merge, true},
		{right, merge, true},
		{left, right, false},
		{merge, root, false},
		{left, left, true},
	} {
		got, known := IsAncestor(ctx, st, tc.old, tc.new)
		if !known || got != tc.ancestor {
			t.Errorf("IsAncestor(%s, %s) = %v, %v; want %v", tc.old, tc.new, got, known, tc.ancestor)
		}
	}
	if _, known := IsAncestor(ctx, st, root, plumbing.NewHash(strings.Repeat("2", 40))); known {
		t.Error("missing commit should be unknown")
	}
}
