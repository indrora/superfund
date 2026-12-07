package gitutil

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/indrora/superfund/internal/names"
)

func TestShortHash(t *testing.T) {
	full := strings.Repeat("0123456789", 4)
	for in, want := range map[string]string{full: full[:ShortHashLen], "abc": "abc", "": ""} {
		if got := ShortHash(in); got != want {
			t.Errorf("ShortHash(%q) = %q, want %q", in, got, want)
		}
	}
}

// put stores an encodable object and returns its hash.
func put(t *testing.T, st *memory.Storage, o interface {
	Encode(plumbing.EncodedObject) error
}) plumbing.Hash {
	t.Helper()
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

func blob(t *testing.T, st *memory.Storage, content string) plumbing.Hash {
	t.Helper()
	obj := st.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, _ := obj.Writer()
	_, _ = w.Write([]byte(content))
	_ = w.Close()
	h, err := st.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func tree(t *testing.T, st *memory.Storage, entries ...object.TreeEntry) plumbing.Hash {
	return put(t, st, &object.Tree{Entries: entries})
}

var commitSeq int

// commit makes a commit; each gets a distinct message, so two with the same
// tree, time and parents are still different commits.
func commit(t *testing.T, st *memory.Storage, tr plumbing.Hash, when time.Time, parents ...plumbing.Hash) plumbing.Hash {
	commitSeq++
	sig := object.Signature{Name: "t", Email: "t@example.com", When: when}
	msg := fmt.Sprintf("commit %d\n", commitSeq)
	return put(t, st, &object.Commit{Author: sig, Committer: sig, Message: msg, TreeHash: tr, ParentHashes: parents})
}

func tag(t *testing.T, st *memory.Storage, target plumbing.Hash, typ plumbing.ObjectType) plumbing.Hash {
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1, 0)}
	return put(t, st, &object.Tag{Name: "v", Tagger: sig, Message: "t\n", Target: target, TargetType: typ})
}

func TestPeel(t *testing.T) {
	st := memory.NewStorage()
	b := blob(t, st, "hi")
	tr := tree(t, st, object.TreeEntry{Name: "f", Mode: filemode.Regular, Hash: b})
	c := commit(t, st, tr, time.Unix(100, 0))
	t1 := tag(t, st, c, plumbing.CommitObject)
	t2 := tag(t, st, t1, plumbing.TagObject)
	tb := tag(t, st, b, plumbing.BlobObject)

	if got, err := PeelToCommit(st, t2); err != nil || got.Hash != c {
		t.Errorf("PeelToCommit(tag of tag) = %v, %v", got, err)
	}
	if got, err := PeelHash(st, t2); err != nil || got != c {
		t.Errorf("PeelHash = %v, %v", got, err)
	}
	if got, err := PeelHash(st, c); err != nil || got != c {
		t.Errorf("PeelHash(commit) = %v, %v", got, err)
	}
	if _, err := PeelToCommit(st, tb); !errors.Is(err, ErrNotCommit) {
		t.Errorf("PeelToCommit(tag of blob) err = %v", err)
	}
	if got, err := PeelToTree(st, t2); err != nil || got == nil || got.Hash != tr {
		t.Errorf("PeelToTree = %v, %v", got, err)
	}
	if got, err := PeelToTree(st, tb); err != nil || got != nil {
		t.Errorf("PeelToTree(tag of blob) = %v, %v; want nil, nil", got, err)
	}

	// A chain longer than MaxTagDepth is refused, not followed forever.
	h := c
	for range MaxTagDepth + 1 {
		h = tag(t, st, h, plumbing.TagObject)
	}
	if _, err := Peel(st, h); !errors.Is(err, ErrTagChain) {
		t.Errorf("long chain err = %v", err)
	}
	if _, err := PeelHash(st, h); !errors.Is(err, ErrTagChain) {
		t.Errorf("PeelHash long chain err = %v", err)
	}
}

func TestResolveHEAD(t *testing.T) {
	st := memory.NewStorage()
	if HeadTarget(st) != "" {
		t.Error("HEAD target in empty storage")
	}
	_ = st.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main"))
	if HeadTarget(st) != "refs/heads/main" {
		t.Errorf("HeadTarget = %q", HeadTarget(st))
	}
	if _, _, ok := ResolveHEAD(st); ok {
		t.Error("unborn HEAD resolved")
	}
	c := commit(t, st, tree(t, st), time.Unix(1, 0))
	_ = st.SetReference(plumbing.NewHashReference("refs/heads/main", c))
	if n, h, ok := ResolveHEAD(st); !ok || n != "refs/heads/main" || h != c {
		t.Errorf("ResolveHEAD = %v %v %v", n, h, ok)
	}
}

func TestWalkTree(t *testing.T) {
	st := memory.NewStorage()
	b := blob(t, st, "x")
	sub := tree(t, st, object.TreeEntry{Name: "c.txt", Mode: filemode.Regular, Hash: b})
	root := tree(t, st,
		object.TreeEntry{Name: "a", Mode: filemode.Dir, Hash: sub},
		object.TreeEntry{Name: "ln", Mode: filemode.Symlink, Hash: b},
		object.TreeEntry{Name: "mod", Mode: filemode.Submodule, Hash: b},
	)
	rt, _ := object.GetTree(st, root)
	var seen []string
	err := WalkTree(context.Background(), rt, func(e Entry) error {
		seen = append(seen, e.Path)
		if e.IsRegular() {
			bl, err := e.Blob()
			if err != nil {
				return err
			}
			if data, err := ReadBlob(bl, 10); err != nil || string(data) != "x" {
				t.Errorf("ReadBlob = %q %v", data, err)
			}
			if _, err := ReadBlob(bl, 0); !errors.Is(err, ErrTooLarge) {
				t.Errorf("ReadBlob over limit err = %v", err)
			}
		}
		if e.IsSymlink() {
			if target, err := e.LinkTarget(); err != nil || target != "x" {
				t.Errorf("LinkTarget = %q %v", target, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(seen, ","); got != "a,a/c.txt,ln" {
		t.Errorf("walked %s (submodules must be skipped)", got)
	}

	// Unsafe names stop the walk, whichever consumer walks. go-git refuses
	// the plain .git spellings itself; the last three only our rule catches.
	zwnj := string(rune(0x200c))
	for _, bad := range []string{".git", ".GIT", "git~1", ".git.", `a\b`, ".g" + zwnj + "it", ".git::$INDEX_ALLOCATION"} {
		evil := tree(t, st, object.TreeEntry{Name: bad, Mode: filemode.Dir, Hash: sub})
		et, _ := object.GetTree(st, evil)
		err := WalkTree(context.Background(), et, func(Entry) error { return nil })
		if !errors.Is(err, names.ErrUnsafePath) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}

	// A cancelled context stops it.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WalkTree(ctx, rt, func(Entry) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled walk err = %v", err)
	}
}

func TestWalkCommitsAndDateOrder(t *testing.T) {
	st := memory.NewStorage()
	tr := tree(t, st)
	// a <- b <- d, a <- c <- d (merge); c and b share a timestamp.
	a := commit(t, st, tr, time.Unix(100, 0))
	b := commit(t, st, tr, time.Unix(200, 0), a)
	c := commit(t, st, tr, time.Unix(200, 0), a)
	d := commit(t, st, tr, time.Unix(300, 0), b, c)

	var got []*object.Commit
	err := WalkCommits(context.Background(), st, []plumbing.Hash{d}, nil, func(c *object.Commit) error {
		got = append(got, c)
		return nil
	})
	if err != nil || len(got) != 4 || got[0].Hash != d || got[3].Hash != a {
		t.Fatalf("WalkCommits = %d commits, %v", len(got), err)
	}
	order := DateOrder(got)
	pos := map[plumbing.Hash]int{}
	for i, c := range order {
		pos[c.Hash] = i
	}
	for _, c := range order {
		for _, p := range c.ParentHashes {
			if pos[p] < pos[c.Hash] {
				t.Errorf("parent %s before child %s", p, c.Hash)
			}
		}
	}

	// Following only first parents skips c.
	n := 0
	_ = WalkCommits(context.Background(), st, []plumbing.Hash{d}, func(c *object.Commit) []plumbing.Hash {
		return c.ParentHashes[:min(1, len(c.ParentHashes))]
	}, func(*object.Commit) error { n++; return nil })
	if n != 3 {
		t.Errorf("first-parent walk saw %d commits, want 3", n)
	}

	// ErrStop ends quietly; a cancelled context doesn't.
	if err := WalkCommits(context.Background(), st, []plumbing.Hash{d}, nil, func(*object.Commit) error { return ErrStop }); err != nil {
		t.Errorf("ErrStop gave %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WalkCommits(ctx, st, []plumbing.Hash{d}, nil, func(*object.Commit) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled walk err = %v", err)
	}
}
