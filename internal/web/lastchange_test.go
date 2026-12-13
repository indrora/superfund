package web

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/indrora/superfund/internal/gitutil/gittest"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
)

// longHistory writes n commits in a line to r. Every commit changes "new";
// "mid" last changes in commit n/2 and "old" only exists unchanged since
// the first. It returns the commits' hashes, oldest first.
func longHistory(t *testing.T, r *git.Repository, n int) []plumbing.Hash {
	t.Helper()
	file := func(s string) gittest.File { return gittest.File{Mode: filemode.Regular, Content: s} }
	var hashes []plumbing.Hash
	for i := 1; i <= n; i++ {
		tree := gittest.Files(t, r.Storer, map[string]gittest.File{
			"old": file("old"),
			"mid": file(fmt.Sprint("mid ", min(i, n/2))),
			"new": file(fmt.Sprint("new ", i)),
		})
		sig := object.Signature{Name: "a", Email: "a@example.com", When: time.Unix(int64(i)*60, 0)}
		c := &object.Commit{Author: sig, Committer: sig, Message: fmt.Sprint("commit ", i), TreeHash: tree}
		if len(hashes) > 0 {
			c.ParentHashes = []plumbing.Hash{hashes[len(hashes)-1]}
		}
		hashes = append(hashes, gittest.Store(t, r.Storer, c))
	}
	return hashes
}

// A walk done in bounded pieces, each resumed where the last stopped, finds
// exactly what one unbounded walk finds.
func TestWalkLastChangesResumes(t *testing.T) {
	r, err := git.Init(memory.NewStorage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	hashes := longHistory(t, r, 12)
	tip, err := r.CommitObject(hashes[len(hashes)-1])
	if err != nil {
		t.Fatal(err)
	}
	names := func() map[string]bool { return map[string]bool{"old": true, "mid": true, "new": true} }

	whole := map[string]*lastChange{}
	if resume, err := walkLastChanges(context.Background(), r.Storer, "", tip, names(), whole, 0); err != nil || resume != nil {
		t.Fatalf("unbounded walk: resume %v, err %v", resume, err)
	}
	for name, want := range map[string]plumbing.Hash{"old": hashes[0], "mid": hashes[5], "new": hashes[11]} {
		if got := whole[name]; got == nil || got.Hash != want.String() {
			t.Errorf("%s: last change %+v, want %s", name, got, want)
		}
	}

	pieces, want, cur, rounds := map[string]*lastChange{}, names(), tip, 0
	for cur != nil {
		if rounds++; rounds > 20 {
			t.Fatal("the walk never finished")
		}
		if cur, err = walkLastChanges(context.Background(), r.Storer, "", cur, want, pieces, 3); err != nil {
			t.Fatal(err)
		}
	}
	if rounds < 2 {
		t.Errorf("the bound never stopped the walk (%d rounds)", rounds)
	}
	for name, w := range whole {
		if got := pieces[name]; got == nil || *got != *w {
			t.Errorf("%s: in pieces %+v, in one walk %+v", name, got, w)
		}
	}
}

// A page view only walks a bounded stretch of history; entries last changed
// further back are found in the background and are there for a later view.
func TestLastChangesFinishInBackground(t *testing.T) {
	oldWalk, oldChunk := lastChangeWalk, lastChangeChunk
	lastChangeWalk, lastChangeChunk = 3, 2
	t.Cleanup(func() { lastChangeWalk, lastChangeChunk = oldWalk, oldChunk })

	logger := log.New(io.Discard)
	st, err := store.Open("", logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repos, err := repo.NewManager(t.TempDir(), st, logger)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repos.Create("long", repo.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	s := &Server{opts: Options{Store: st, Repos: repos}, log: logger}
	// Registered after the store's: background walks end before it closes.
	t.Cleanup(s.lastJobs.wg.Wait)

	// Written through a plain open: OpenRead's snapshot is for reading only.
	wr, err := git.PlainOpen(repos.Path("long"))
	if err != nil {
		t.Fatal(err)
	}
	hashes := longHistory(t, wr, 12)
	r, closeRepo, err := repos.OpenRead("long")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeRepo() })
	tip, err := r.CommitObject(hashes[len(hashes)-1])
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"old", "mid", "new"}

	got, pending := s.lastChanges(context.Background(), r, "long", tip, "", names)
	if !pending {
		t.Fatalf("first view: not pending, though the walk is bounded to %d commits; got %v", lastChangeWalk, got)
	}
	if got["new"] == nil || got["new"].Hash != hashes[11].String() {
		t.Errorf("first view: new = %+v, want %s", got["new"], hashes[11])
	}
	if got["old"] != nil {
		t.Errorf("first view already dated old (%+v): the bound did nothing", got["old"])
	}

	deadline := time.Now().Add(10 * time.Second)
	for pending {
		if time.Now().After(deadline) {
			t.Fatal("the background walk never finished")
		}
		time.Sleep(5 * time.Millisecond)
		got, pending = s.lastChanges(context.Background(), r, "long", tip, "", names)
	}
	for name, want := range map[string]plumbing.Hash{"old": hashes[0], "mid": hashes[5], "new": hashes[11]} {
		if g := got[name]; g == nil || g.Hash != want.String() {
			t.Errorf("after the background walk: %s = %+v, want %s", name, g, want)
		}
	}
	var cached lastChangeSet
	if err := st.Get(store.KeyLastChange("long", tip.Hash.String(), ""), &cached); err != nil || cached.Resume != "" {
		t.Errorf("cache after the walk: resume %q, err %v; want a finished set", cached.Resume, err)
	}
}
