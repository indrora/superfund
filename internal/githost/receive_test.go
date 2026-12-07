package githost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/gitutil/gittest"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/testenv"
)

// pusher builds objects on the "client" side and pushes chosen ones,
// so tests can send packs no honest git client would.
type pusher struct {
	t     *testing.T
	svc   *Service
	repos *repo.Manager
	log   *events.Log
	src   *memory.Storage // the client's objects
	id    Identity        // who pushes; an admin unless a test says otherwise
	n     int
}

func newPusher(t *testing.T) *pusher {
	t.Helper()
	logger := log.New(io.Discard)
	repos, st := testenv.Repos(t, filepath.Join(t.TempDir(), "data"), logger)
	evlog, bus := testenv.Events(t, st, logger)
	return &pusher{t: t, svc: &Service{Repos: repos, Bus: bus, Log: logger}, repos: repos, log: evlog,
		src: memory.NewStorage(), id: Identity{Admin: true}}
}

// commit makes a commit with one file named file (and, if dir isn't "", that
// file inside a directory dir). It returns the commit, tree, subtree and
// blob hashes.
func (p *pusher) commit(dir, file string, parents ...plumbing.Hash) []plumbing.Hash {
	p.n++
	b := gittest.Blob(p.t, p.src, fmt.Sprintf("content %d\n", p.n))
	inner := gittest.Store(p.t, p.src, &object.Tree{Entries: []object.TreeEntry{{Name: file, Mode: filemode.Regular, Hash: b}}})
	root, sub := inner, plumbing.ZeroHash
	if dir != "" {
		sub = inner
		root = gittest.Store(p.t, p.src, &object.Tree{Entries: []object.TreeEntry{{Name: dir, Mode: filemode.Dir, Hash: sub}}})
	}
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(int64(1000+p.n), 0)}
	c := gittest.Store(p.t, p.src, &object.Commit{Author: sig, Committer: sig, Message: fmt.Sprintf("c%d\n", p.n), TreeHash: root, ParentHashes: parents})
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
	out, err := p.tryPush(cmds, objs)
	if err != nil {
		p.t.Fatalf("ReceivePack: %v (output %q)", err, out)
	}
	return out
}

// tryPush is push for a push that may be refused outright.
func (p *pusher) tryPush(cmds []command, objs []plumbing.Hash) (string, error) {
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
	// git sends no pack when every command is a delete.
	deletesOnly := true
	for _, c := range cmds {
		deletesOnly = deletesOnly && c.new.IsZero()
	}
	if !deletesOnly {
		if _, err := packfile.NewEncoder(&in, p.src, false).Encode(objs, 10); err != nil {
			p.t.Fatal(err)
		}
	}
	var out, stderr bytes.Buffer
	err := p.svc.ReceivePack(context.Background(), "proj", p.id, &in, &out, &stderr)
	return out.String() + stderr.String(), err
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

// TestDeleteDefaultBranch: the default branch can only be deleted last, and
// deleting it then moves the whole repository to the trash.
func TestDeleteDefaultBranch(t *testing.T) {
	p := newPusher(t)
	zero := plumbing.ZeroHash
	c := p.commit("", "a.txt")
	out := p.push([]command{
		{zero, c[0], "refs/heads/main"},
		{zero, c[0], "refs/heads/dev"},
		{zero, c[0], "refs/tags/v1"},
	}, c)
	if strings.Count(out, "ok refs/") != 3 {
		t.Fatalf("setup: %q", out)
	}

	refused := func(what string, cmds []command) string {
		t.Helper()
		out := p.push(cmds, nil)
		if !strings.Contains(out, "ng refs/heads/main refusing to delete the default branch") ||
			!strings.Contains(out, "git push --force origin :main") {
			t.Errorf("%s: %q", what, out)
		}
		if p.ref("refs/heads/main") != c[0] {
			t.Fatalf("%s: main was deleted", what)
		}
		return out
	}
	refused("dev and v1 remain", []command{{c[0], zero, "refs/heads/main"}})
	// A tag alone also keeps main, and so does a branch the same push creates.
	out = refused("v1 remains", []command{{c[0], zero, "refs/heads/main"}, {c[0], zero, "refs/heads/dev"}})
	if !strings.Contains(out, "ok refs/heads/dev") {
		t.Fatalf("dev delete should still go through: %q", out)
	}
	out = refused("new branch created", []command{{c[0], zero, "refs/heads/main"}, {c[0], zero, "refs/tags/v1"}, {zero, c[0], "refs/heads/next"}})
	if !strings.Contains(out, "ok refs/heads/next") || !strings.Contains(out, "ok refs/tags/v1") {
		t.Fatalf("other commands should still go through: %q", out)
	}
	if out := p.push([]command{{c[0], zero, "refs/heads/next"}}, nil); !strings.Contains(out, "ok refs/heads/next") {
		t.Fatalf("delete next: %q", out)
	}

	// main is the last ref: deleting it deletes the repository, into the trash.
	out = p.push([]command{{c[0], zero, "refs/heads/main"}}, nil)
	if !strings.Contains(out, "ok refs/heads/main") || !strings.Contains(out, "Deleted repository proj") {
		t.Fatalf("last delete: %q", out)
	}
	if _, err := p.repos.Get("proj"); !errors.Is(err, repo.ErrNotFound) {
		t.Fatalf("repo still exists: %v", err)
	}
	trash, err := p.repos.Trash()
	if err != nil || len(trash) != 1 || trash[0].Name != "proj" {
		t.Fatalf("trash = %+v, %v", trash, err)
	}
	// ...and it can be restored with its objects.
	if _, err := p.repos.Restore(trash[0].ID, ""); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if !p.stored(c[0]) {
		t.Error("restored repo lost its objects")
	}
}

// TestDeleteLastBranchWhileRead: deleting the last branch while a clone is
// reading the repository (which on Windows blocks moving it to the trash)
// leaves the repository whole and empty, and tells the pusher so. Elsewhere
// open files don't block the move, so it is simply deleted.
func TestDeleteLastBranchWhileRead(t *testing.T) {
	p := newPusher(t)
	p.repos.SetBusyWait(100 * time.Millisecond)
	zero := plumbing.ZeroHash
	c := p.commit("", "a.txt")
	p.push([]command{{zero, c[0], "refs/heads/main"}}, c)

	// A reader in the middle of a clone: it has read objects and keeps the
	// pack open until it closes.
	r, closeRepo, err := p.repos.OpenRead("proj")
	if err != nil {
		t.Fatal(err)
	}
	defer closeRepo()
	if _, err := r.CommitObject(c[0]); err != nil {
		t.Fatal(err)
	}

	out := p.push([]command{{c[0], zero, "refs/heads/main"}}, nil)
	if !strings.Contains(out, "ok refs/heads/main") {
		t.Fatalf("delete main: %q", out)
	}
	if runtime.GOOS != "windows" {
		if !strings.Contains(out, "Deleted repository proj") {
			t.Fatalf("not deleted: %q", out)
		}
		return
	}
	if !strings.Contains(out, "Could not move repository proj to the trash: it is in use") ||
		strings.Contains(out, "Deleted repository") || strings.Contains(out, `\`) {
		t.Fatalf("in-use delete: %q", out)
	}
	if _, err := p.repos.Get("proj"); err != nil {
		t.Fatalf("repo lost its metadata: %v", err)
	}
	if p.ref("refs/heads/main") != zero {
		t.Fatal("main still exists")
	}
	// Once the reader is done, an admin delete goes through.
	_ = closeRepo()
	if _, err := p.repos.Delete("proj", "admin"); err != nil {
		t.Fatalf("delete after the reader closed: %v", err)
	}
}

// TestPushRacesDelete: a repository deleted, or deleted and made again,
// while a push uploads must not get the push's objects or refs. Before the
// fix the push recreated repos/proj.git without metadata, which blocked the
// name until a restart.
func TestPushRacesDelete(t *testing.T) {
	zero := plumbing.ZeroHash
	for _, tc := range []struct {
		name     string
		existing bool // the repo exists before the push (else the push creates it)
		recreate bool // something else takes the name after the delete
	}{
		{"delete", true, false},
		{"delete and recreate", true, true},
		{"auto-created then deleted", false, false},
		{"auto-created then replaced", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPusher(t)
			base := p.commit("", "a.txt")
			if tc.existing {
				p.push([]command{{zero, base[0], "refs/heads/main"}}, base)
			}
			next := p.commit("", "b.txt")
			p.svc.beforeRefs = func() {
				p.svc.beforeRefs = nil
				if _, err := p.repos.Delete("proj", "admin"); err != nil {
					t.Errorf("delete during push: %v", err)
				}
				if tc.recreate {
					if _, err := p.repos.Create("proj", repo.CreateOptions{}); err != nil {
						t.Errorf("recreate during push: %v", err)
					}
				}
			}
			out := p.push([]command{{zero, next[0], "refs/heads/dev"}}, next)
			if !strings.Contains(out, "ng refs/heads/dev repository was deleted or replaced") {
				t.Errorf("push output: %q", out)
			}
			if !tc.recreate {
				// Nothing may have made the directory again...
				if _, err := os.Stat(p.repos.Path("proj")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("deleted repo's directory is back: %v", err)
				}
				// ...so the name is free.
				if _, err := p.repos.Create("proj", repo.CreateOptions{}); err != nil {
					t.Fatalf("create after the raced push: %v", err)
				}
			}
			// The repo now under the name holds nothing the push sent.
			if p.stored(next[0]) || p.ref("refs/heads/dev") != zero {
				t.Error("the push's objects or ref landed in the new repo")
			}
			// Nor did they go into the trashed copy.
			trash, err := p.repos.Trash()
			if err != nil || len(trash) != 1 {
				t.Fatalf("trash = %+v, %v", trash, err)
			}
			tr, err := git.PlainOpen(filepath.Join(p.repos.Root(), "trash", trash[0].ID+".git"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tr.Storer.EncodedObject(plumbing.AnyObject, next[0]); err == nil {
				t.Error("the push's objects landed in the trashed repo")
			}
		})
	}
}

// tag makes an annotated tag of target.
func (p *pusher) tag(name string, target plumbing.Hash, typ plumbing.ObjectType) plumbing.Hash {
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(5000, 0)}
	return gittest.Store(p.t, p.src, &object.Tag{Name: name, Tagger: sig, Message: name + "\n", TargetType: typ, Target: target})
}

// pushKinds returns the kind of each ref update in the newest push event.
func (p *pusher) pushKinds() map[string]string {
	p.t.Helper()
	evs, _, err := p.log.List(events.Query{Repo: "proj", Type: events.TypePush, Limit: 1})
	if err != nil || len(evs) == 0 {
		p.t.Fatalf("no push event: %v", err)
	}
	var d events.PushData
	if err := evs[0].Decode(&d); err != nil {
		p.t.Fatal(err)
	}
	out := map[string]string{}
	for _, c := range d.Commands {
		out[c.Ref] = c.Kind
	}
	return out
}

// TestPushRefRules covers the per-ref and per-object rules a push meets
// after authorization.
func TestPushRefRules(t *testing.T) {
	p := newPusher(t)
	zero := plumbing.ZeroHash

	// A first push that lands nothing (a branch at a blob) doesn't leave an
	// empty repository behind.
	b := gittest.Blob(p.t, p.src, "not a commit\n")
	out := p.push([]command{{zero, b, "refs/heads/blob"}}, []plumbing.Hash{b})
	if !strings.Contains(out, "ng refs/heads/blob branches must point at commits") {
		t.Fatalf("branch at blob: %q", out)
	}
	if _, err := p.repos.Get("proj"); !errors.Is(err, repo.ErrNotFound) {
		t.Fatalf("failed first push left a repository: %v", err)
	}

	// With no main, HEAD goes to master rather than another new branch.
	c1 := p.commit("", "a.txt")
	out = p.push([]command{{zero, c1[0], "refs/heads/aaa"}, {zero, c1[0], "refs/heads/master"}}, c1)
	if strings.Count(out, "ok refs/") != 2 {
		t.Fatalf("first push: %q", out)
	}
	r, _ := p.repos.Open("proj")
	if head, _ := r.Storer.Reference(plumbing.HEAD); head == nil || head.Target() != "refs/heads/master" {
		t.Errorf("HEAD = %v, want refs/heads/master", head)
	}

	// Tags may point at any object, and an annotated tag's target must exist.
	ghost := plumbing.NewHash("2222222222222222222222222222222222222222")
	bad := p.tag("bad", ghost, plumbing.CommitObject)
	out = p.push([]command{{zero, bad, "refs/tags/bad"}}, []plumbing.Hash{bad})
	if !strings.Contains(out, "ng refs/tags/bad missing necessary objects") || p.stored(bad) {
		t.Errorf("tag of missing object: %q", out)
	}
	v1 := p.tag("v1", c1[0], plumbing.CommitObject)
	if out := p.push([]command{{zero, v1, "refs/tags/v1"}}, []plumbing.Hash{v1}); !strings.Contains(out, "ok refs/tags/v1") {
		t.Fatalf("tag: %q", out)
	}

	// Updates are logged by kind; a tag that moves counts as a force push.
	c2 := p.commit("", "a.txt", c1[0])
	v1b := p.tag("v1", c2[0], plumbing.CommitObject)
	out = p.push([]command{{c1[0], c2[0], "refs/heads/master"}, {v1, v1b, "refs/tags/v1"}}, append(c2, v1b))
	if strings.Count(out, "ok refs/") != 2 {
		t.Fatalf("update: %q", out)
	}
	kinds := p.pushKinds()
	if kinds["refs/heads/master"] != events.KindFastForward || kinds["refs/tags/v1"] != events.KindForce {
		t.Errorf("kinds = %v", kinds)
	}
}

// TestPushAuthorization: repository-level rules for pushers who aren't
// admins, checked here so they don't depend on the ssh end-to-end test.
func TestPushAuthorization(t *testing.T) {
	p := newPusher(t)
	zero := plumbing.ZeroHash
	c := p.commit("", "a.txt")
	p.push([]command{{zero, c[0], "refs/heads/main"}}, c)
	next := p.commit("", "a.txt", c[0])
	update := []command{{c[0], next[0], "refs/heads/main"}}

	set := func(fn func(*repo.Meta)) {
		t.Helper()
		if _, err := p.repos.Update("proj", func(m *repo.Meta) error { fn(m); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(who Identity, want string) {
		t.Helper()
		p.id = who
		out, err := p.tryPush(update, next)
		if !errors.Is(err, ErrDenied) || !strings.Contains(out, want) {
			t.Errorf("%+v: err=%v out=%q, want %q", who, err, out, want)
		}
		if p.ref("refs/heads/main") != c[0] {
			t.Fatal("refused push moved main")
		}
	}
	user, admin := Identity{}, Identity{Admin: true}

	set(func(m *repo.Meta) { m.Locked = true })
	refused(user, "is locked")
	set(func(m *repo.Meta) { m.Locked = false; m.Mirror = true })
	refused(user, "is a mirror")
	refused(admin, "is a mirror") // mirrors are read-only for everyone
	set(func(m *repo.Meta) { m.Mirror = false })

	p.id = user
	if out := p.push(update, next); !strings.Contains(out, "ok refs/heads/main") {
		t.Errorf("unlocked: %q", out)
	}
}

// brokenRefs is a ref storer whose refs can't be listed.
type brokenRefs struct{ storer.ReferenceStorer }

func (brokenRefs) IterReferences() (storer.ReferenceIter, error) {
	return nil, errors.New("disk on fire")
}

// TestDeleteIfEmptyUnreadableRefs: when the refs can't be re-read after the
// default branch was deleted, the repository stays (unreadable must never
// mean empty) and the error comes back, so the pusher hears why rather than
// getting neither "Deleted" nor the kept message.
func TestDeleteIfEmptyUnreadableRefs(t *testing.T) {
	p := newPusher(t)
	c := p.commit("", "a.txt")
	p.push([]command{{plumbing.ZeroHash, c[0], "refs/heads/main"}}, c)

	unlock := p.repos.Lock("proj")
	entry, err := p.svc.deleteIfEmptyLocked("proj", brokenRefs{}, p.id)
	unlock()
	if entry != nil || err == nil {
		t.Fatalf("entry=%v err=%v, want nil entry and an error", entry, err)
	}
	if msg := keptMessage("proj", err); !strings.Contains(msg, "internal error") || strings.Contains(msg, "disk on fire") {
		t.Errorf("kept message: %q", msg)
	}
	if _, err := p.repos.Get("proj"); err != nil {
		t.Fatalf("repository was deleted: %v", err)
	}
}

// TestPushWrongTypes: objects that link to an object of the wrong type are
// refused like git fsck would, whether the target is in the push or already
// in the repository.
func TestPushWrongTypes(t *testing.T) {
	p := newPusher(t)
	zero := plumbing.ZeroHash
	base := p.commit("", "a.txt") // commit, tree, blob
	p.push([]command{{zero, base[0], "refs/heads/main"}}, base)
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(9000, 0)}
	commitOf := func(tree plumbing.Hash, parents ...plumbing.Hash) plumbing.Hash {
		return gittest.Store(p.t, p.src, &object.Commit{Author: sig, Committer: sig, Message: "bad\n", TreeHash: tree, ParentHashes: parents})
	}
	newBlob := gittest.Blob(p.t, p.src, "fresh\n")
	newTree := gittest.Store(p.t, p.src, &object.Tree{Entries: []object.TreeEntry{{Name: "f", Mode: filemode.Regular, Hash: newBlob}}})
	dirIsBlob := gittest.Store(p.t, p.src, &object.Tree{Entries: []object.TreeEntry{{Name: "d", Mode: filemode.Dir, Hash: base[2]}}})
	fileIsTree := gittest.Store(p.t, p.src, &object.Tree{Entries: []object.TreeEntry{{Name: "f", Mode: filemode.Regular, Hash: newTree}}})

	// Each push sends exactly the objects listed, tip first; base's objects
	// are already in the repository and aren't sent again.
	cases := []struct {
		name string
		ref  string
		objs []plumbing.Hash
	}{
		{"commit whose tree is a blob in the push", "refs/heads/bad", []plumbing.Hash{commitOf(newBlob), newBlob}},
		{"commit whose tree is a blob in the repo", "refs/heads/bad", []plumbing.Hash{commitOf(base[2])}},
		{"commit whose parent is a tree", "refs/heads/bad", []plumbing.Hash{commitOf(base[1], base[1])}},
		{"dir entry that is a blob", "refs/heads/bad", []plumbing.Hash{commitOf(dirIsBlob, base[0]), dirIsBlob}},
		{"file entry that is a tree", "refs/heads/bad", []plumbing.Hash{commitOf(fileIsTree, base[0]), fileIsTree, newTree, newBlob}},
		{"tag that says commit but names a blob", "refs/tags/bad", []plumbing.Hash{p.tag("bad", base[2], plumbing.CommitObject)}},
	}
	for _, tc := range cases {
		tip := tc.objs[0]
		out := p.push([]command{{zero, tip, tc.ref}}, tc.objs)
		if !strings.Contains(out, "ng "+tc.ref+" invalid objects") || p.stored(tip) {
			t.Errorf("%s: %q", tc.name, out)
		}
	}

	// A tag that tells the truth about a blob is fine.
	good := p.tag("blob", base[2], plumbing.BlobObject)
	if out := p.push([]command{{zero, good, "refs/tags/blob"}}, []plumbing.Hash{good}); !strings.Contains(out, "ok refs/tags/blob") {
		t.Errorf("honest blob tag: %q", out)
	}
}
