package githost

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
)

// pusher builds objects on the "client" side and pushes chosen ones,
// so tests can send packs no honest git client would.
type pusher struct {
	t     *testing.T
	svc   *Service
	repos *repo.Manager
	src   *memory.Storage // the client's objects
	n     int
}

func newPusher(t *testing.T) *pusher {
	t.Helper()
	logger := log.New(io.Discard)
	st, err := store.Open("", logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	repos, err := repo.NewManager(filepath.Join(t.TempDir(), "data"), st, logger)
	if err != nil {
		t.Fatal(err)
	}
	bus := events.NewBus(events.NewLog(st, 0, func(string) bool { return true }), logger)
	t.Cleanup(bus.Close)
	return &pusher{t: t, svc: &Service{Repos: repos, Bus: bus, Log: logger}, repos: repos, src: memory.NewStorage()}
}

func (p *pusher) store(o interface{ Encode(plumbing.EncodedObject) error }) plumbing.Hash {
	obj := p.src.NewEncodedObject()
	if err := o.Encode(obj); err != nil {
		p.t.Fatal(err)
	}
	h, err := p.src.SetEncodedObject(obj)
	if err != nil {
		p.t.Fatal(err)
	}
	return h
}

func (p *pusher) blob(s string) plumbing.Hash {
	obj := p.src.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, _ := obj.Writer()
	_, _ = w.Write([]byte(s))
	_ = w.Close()
	h, _ := p.src.SetEncodedObject(obj)
	return h
}

// commit makes a commit with one file named file (and, if dir isn't "", that
// file inside a directory dir). It returns the commit, tree, subtree and
// blob hashes.
func (p *pusher) commit(dir, file string, parents ...plumbing.Hash) []plumbing.Hash {
	p.n++
	b := p.blob(fmt.Sprintf("content %d\n", p.n))
	inner := p.store(&object.Tree{Entries: []object.TreeEntry{{Name: file, Mode: filemode.Regular, Hash: b}}})
	root, sub := inner, plumbing.ZeroHash
	if dir != "" {
		sub = inner
		root = p.store(&object.Tree{Entries: []object.TreeEntry{{Name: dir, Mode: filemode.Dir, Hash: sub}}})
	}
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(int64(1000+p.n), 0)}
	c := p.store(&object.Commit{Author: sig, Committer: sig, Message: fmt.Sprintf("c%d\n", p.n), TreeHash: root, ParentHashes: parents})
	out := []plumbing.Hash{c, root, b}
	if !sub.IsZero() {
		out = append(out, sub)
	}
	return out
}

type command struct {
	old, new plumbing.Hash
	ref      string
}

// push sends cmds and a pack of exactly objs, and returns the report.
func (p *pusher) push(cmds []command, objs []plumbing.Hash) string {
	p.t.Helper()
	var in bytes.Buffer
	enc := pktline.NewEncoder(&in)
	for i, c := range cmds {
		line := fmt.Sprintf("%s %s %s", c.old, c.new, c.ref)
		if i == 0 {
			line += "\x00report-status"
		}
		if err := enc.EncodeString(line + "\n"); err != nil {
			p.t.Fatal(err)
		}
	}
	_ = enc.Flush()
	if _, err := packfile.NewEncoder(&in, p.src, false).Encode(objs, 10); err != nil {
		p.t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	id := Identity{Admin: true}
	if err := p.svc.ReceivePack(context.Background(), "proj", id, &in, &out, &stderr); err != nil {
		p.t.Fatalf("ReceivePack: %v (stderr %q)", err, stderr.String())
	}
	return out.String() + stderr.String()
}

// stored reports whether the server's repository holds h.
func (p *pusher) stored(h plumbing.Hash) bool {
	r, err := p.repos.Open("proj")
	if err != nil {
		p.t.Fatal(err)
	}
	_, err = r.Storer.EncodedObject(plumbing.AnyObject, h)
	return err == nil
}

func (p *pusher) ref(name string) plumbing.Hash {
	r, err := p.repos.Open("proj")
	if err != nil {
		p.t.Fatal(err)
	}
	ref, err := r.Storer.Reference(plumbing.ReferenceName(name))
	if err != nil {
		return plumbing.ZeroHash
	}
	return ref.Hash()
}

// TestPushQuarantine: a push whose objects don't link up is refused as a
// whole and leaves no objects behind, so a later push can't build on them.
func TestPushQuarantine(t *testing.T) {
	p := newPusher(t)
	zero := plumbing.ZeroHash

	// A complete first push creates the repo.
	first := p.commit("", "a.txt")
	if out := p.push([]command{{zero, first[0], "refs/heads/main"}}, first); !strings.Contains(out, "ok refs/heads/main") {
		t.Fatalf("first push: %q", out)
	}
	// An honest incremental push: only the new objects.
	second := p.commit("", "a.txt", first[0])
	if out := p.push([]command{{first[0], second[0], "refs/heads/main"}}, second); !strings.Contains(out, "ok refs/heads/main") {
		t.Fatalf("second push: %q", out)
	}
	if !p.stored(second[0]) || p.ref("refs/heads/main") != second[0] {
		t.Fatal("second push not stored")
	}

	// A commit whose parent nobody has.
	orphanParent := p.commit("", "x.txt")
	orphan := p.commit("", "y.txt", orphanParent[0])
	out := p.push([]command{{zero, orphan[0], "refs/heads/orphan"}}, orphan)
	if !strings.Contains(out, "ng refs/heads/orphan missing necessary objects") {
		t.Errorf("missing parent: %q", out)
	}
	if p.stored(orphan[0]) || p.ref("refs/heads/orphan") != zero {
		t.Error("missing parent: objects or ref were kept")
	}

	// A good commit smuggling in a garbage one (missing parent) that no ref
	// points at: the whole pack is refused, the good commit too.
	good := p.commit("", "a.txt", second[0])
	garbage := p.commit("", "g.txt", orphanParent[0])
	out = p.push([]command{{second[0], good[0], "refs/heads/main"}}, append(append([]plumbing.Hash{}, good...), garbage...))
	if !strings.Contains(out, "ng refs/heads/main missing necessary objects") {
		t.Errorf("garbage object: %q", out)
	}
	if p.stored(garbage[0]) || p.stored(good[0]) || p.ref("refs/heads/main") != second[0] {
		t.Error("garbage object: objects or ref were kept")
	}
	// ...so building on the garbage later still fails.
	onGarbage := p.commit("", "h.txt", garbage[0])
	out = p.push([]command{{zero, onGarbage[0], "refs/heads/sneaky"}}, onGarbage)
	if !strings.Contains(out, "ng refs/heads/sneaky missing necessary objects") || p.stored(onGarbage[0]) {
		t.Errorf("built on garbage: %q", out)
	}

	// A ref to an object that wasn't sent.
	out = p.push([]command{{zero, plumbing.NewHash("1111111111111111111111111111111111111111"), "refs/heads/ghost"}}, nil)
	if !strings.Contains(out, "ng refs/heads/ghost missing necessary objects") {
		t.Errorf("missing tip: %q", out)
	}

	// Trees with a .git directory, in any spelling, never get in.
	for _, dir := range []string{".git", ".GIT", "git~1", ".git."} {
		evil := p.commit(dir, "config", second[0])
		out = p.push([]command{{zero, evil[0], "refs/heads/evil"}}, evil)
		if !strings.Contains(out, "ng refs/heads/evil tree contains an unsafe path") || p.stored(evil[0]) {
			t.Errorf("%q tree: %q", dir, out)
		}
	}

	// Nothing failed pushes sent was left in the repository.
	r, _ := p.repos.Open("proj")
	n := 0
	iter, _ := r.Storer.IterEncodedObjects(plumbing.CommitObject)
	_ = iter.ForEach(func(plumbing.EncodedObject) error { n++; return nil })
	if n != 2 {
		t.Errorf("repository holds %d commits, want 2", n)
	}
}
