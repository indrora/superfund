package web

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/githost"
	"github.com/indrora/superfund/internal/gitutil"
	"github.com/indrora/superfund/internal/gitutil/gittest"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
)

// graphEnv is a web server with a store and one on-disk repo, "g", that the
// test writes commits and refs into as a push would.
type graphEnv struct {
	s     *Server
	st    *store.Store
	repos *repo.Manager
	w     *git.Repository // writable handle on "g"
	tree  plumbing.Hash
	clock time.Time
	// New commits wait in mem until the next setRef packs them into "g".
	mem     *memory.Storage
	pending []plumbing.Hash
}

func newGraphEnv(t *testing.T) *graphEnv {
	t.Helper()
	logger := log.New(tlog{t})
	st, err := store.Open("", logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repos, err := repo.NewManager(t.TempDir(), st, logger)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repos.Create("g", repo.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	s, err := New(Options{Repos: repos, Git: &githost.Service{Repos: repos, Log: logger}, Store: st,
		Events: events.NewLog(st, 0, func(string) bool { return true }), Config: func() *config.Config { return cfg }, Log: logger})
	if err != nil {
		t.Fatal(err)
	}
	w, err := git.PlainOpen(repos.Path("g"))
	if err != nil {
		t.Fatal(err)
	}
	e := &graphEnv{s: s, st: st, repos: repos, w: w, clock: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), mem: memory.NewStorage()}
	obj := e.mem.NewEncodedObject()
	_ = (&object.Tree{}).Encode(obj)
	e.tree, _ = e.mem.SetEncodedObject(obj)
	e.pending = append(e.pending, e.tree)
	return e
}

// pack writes objects from src into "g" as one pack: loose objects make
// the tests slow on Windows.
func (e *graphEnv) pack(t *testing.T, src storer.EncodedObjectStorer, hashes []plumbing.Hash) {
	t.Helper()
	pw, err := e.w.Storer.(storer.PackfileWriter).PackfileWriter()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := packfile.NewEncoder(pw, src, false).Encode(hashes, 0); err != nil {
		t.Fatal(err)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
}

// load copies a generated history into "g".
func (e *graphEnv) load(t *testing.T, src *git.Repository) {
	t.Helper()
	var hashes []plumbing.Hash
	objs, _ := src.Storer.IterEncodedObjects(plumbing.AnyObject)
	_ = objs.ForEach(func(o plumbing.EncodedObject) error {
		hashes = append(hashes, o.Hash())
		return nil
	})
	e.pack(t, src.Storer, hashes)
	refs, _ := src.References()
	_ = refs.ForEach(func(r *plumbing.Reference) error { return e.w.Storer.SetReference(r) })
}

// commit writes a commit one minute after the last one.
func (e *graphEnv) commit(t *testing.T, msg string, parents ...plumbing.Hash) plumbing.Hash {
	t.Helper()
	e.clock = e.clock.Add(time.Minute)
	sig := object.Signature{Name: "T", Email: "t@example.com", When: e.clock}
	c := object.Commit{Author: sig, Committer: sig, Message: msg, TreeHash: e.tree, ParentHashes: parents}
	obj := e.mem.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		t.Fatal(err)
	}
	h, err := e.mem.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	e.pending = append(e.pending, h)
	return h
}

func (e *graphEnv) setRef(t *testing.T, name string, h plumbing.Hash) {
	t.Helper()
	if len(e.pending) > 0 {
		e.pack(t, e.mem, e.pending)
		e.pending = nil
	}
	if err := e.w.Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName(name), h)); err != nil {
		t.Fatal(err)
	}
}

func (e *graphEnv) ref(t *testing.T, name string) plumbing.Hash {
	t.Helper()
	r, err := e.w.Reference(plumbing.ReferenceName(name), true)
	if err != nil {
		t.Fatal(err)
	}
	return r.Hash()
}

// open returns a fresh read snapshot of "g", as a request gets.
func (e *graphEnv) open(t *testing.T) *git.Repository {
	t.Helper()
	r, closeRepo, err := e.repos.OpenRead("g")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeRepo() })
	return r
}

func (e *graphEnv) tips(t *testing.T, view string) []plumbing.Hash {
	t.Helper()
	tips, err := viewTips(e.open(t), view)
	if err != nil {
		t.Fatal(err)
	}
	return tips
}

func (e *graphEnv) refresh(t *testing.T, view string) {
	t.Helper()
	if err := e.s.refreshGraph(context.Background(), "g", view); err != nil {
		t.Fatal(err)
	}
}

func (e *graphEnv) meta(t *testing.T, view string) graphMeta {
	t.Helper()
	var m graphMeta
	if err := e.st.Get(store.KeyGraphMeta("g", graphViewID(view)), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// stored reads a view's whole index (failing if it isn't current) and
// checks it against the graph invariants and the commits its tips reach.
func (e *graphEnv) stored(t *testing.T, view string) ([]*object.Commit, []graphCell) {
	t.Helper()
	r, tips := e.open(t), e.tips(t, view)
	rows, more, err := e.s.readGraph(r, "g", view, tips, 0, 1<<30)
	if err != nil || more {
		t.Fatalf("read %s: more=%v err=%v", view, more, err)
	}
	var commits []*object.Commit
	var cells []graphCell
	for _, row := range rows {
		c, err := parseCell(row.G)
		if err != nil {
			t.Fatal(err)
		}
		commits, cells = append(commits, row.Commit), append(cells, c)
	}
	checkGraph(t, commits, cells, true)
	want := map[plumbing.Hash]bool{}
	_ = gitutil.WalkCommits(context.Background(), r.Storer, tips, nil, func(c *object.Commit) error {
		want[c.Hash] = true
		return nil
	})
	if len(want) != len(commits) {
		t.Fatalf("%s: index has %d commits, history %d", view, len(commits), len(want))
	}
	for _, c := range commits {
		if !want[c.Hash] {
			t.Fatalf("%s: %s isn't in the history", view, c.Hash)
		}
	}
	return commits, cells
}

// sameAsFresh checks a view's index is exactly a fresh layout of its tips.
func (e *graphEnv) sameAsFresh(t *testing.T, view string) {
	t.Helper()
	commits, cells := e.stored(t, view)
	l := layout(t, e.open(t), e.tips(t, view), graphDepth)
	if len(l.Commits) != len(commits) {
		t.Fatalf("%s: %d rows, fresh layout %d", view, len(commits), len(l.Commits))
	}
	for i := range commits {
		if commits[i].Hash != l.Commits[i].Hash || cells[i].encode() != l.Cells[i].encode() {
			t.Fatalf("%s: row %d differs from a fresh layout", view, i)
		}
	}
}

func (e *graphEnv) counts() (builds, extends int64) {
	return e.s.graphs.builds.Load(), e.s.graphs.extends.Load()
}

// TestGraphIndexCache: pages come from the index, built once per view and
// equal to laying the page out directly; a corrupt entry falls back.
func TestGraphIndexCache(t *testing.T) {
	e := newGraphEnv(t)
	e.load(t, gittest.Build(t, memory.NewStorage(), gittest.Options{Seed: 7, MainLen: 40, MaxDepth: 4, BranchPct: 35}).Repo)
	ctx := context.Background()
	page := func(view string, skip int) []graphRow {
		t.Helper()
		r, tips := e.open(t), e.tips(t, view)
		got, more, err := e.s.graphPage(ctx, r, "g", view, tips, skip, commitsPerPage)
		if err != nil {
			t.Fatal(err)
		}
		want, wantMore, _ := graphPageDirect(ctx, r.Storer, tips, skip, commitsPerPage)
		if more != wantMore || len(got) != len(want) {
			t.Fatalf("%s at %d: %d rows more=%v, direct %d rows more=%v", view, skip, len(got), more, len(want), wantMore)
		}
		for i := range got {
			if got[i].Commit.Hash != want[i].Commit.Hash || got[i].G != want[i].G || got[i].Commit.Message != want[i].Commit.Message {
				t.Fatalf("%s at %d: row %d differs from the direct layout", view, skip, i)
			}
		}
		return got
	}
	page(graphViewAll, 0) // builds the index
	e.stored(t, graphViewAll)
	if b, _ := e.counts(); b != 1 {
		t.Fatalf("%d builds", b)
	}
	for _, skip := range []int{0, 150, 0, 250} {
		page(graphViewAll, skip)
	}
	if b, x := e.counts(); b != 1 || x != 0 {
		t.Fatalf("pages rebuilt the index: builds=%d extends=%d", b, x)
	}
	// Another view is another index.
	page("ref:refs/heads/main", 0)
	if b, _ := e.counts(); b != 2 {
		t.Fatalf("ref view: %d builds", b)
	}

	// Corrupt every chunk: the page still renders (laid out directly) and
	// the entry is dropped, so the next page rebuilds it.
	m := e.meta(t, graphViewAll)
	for k := 0; k*graphChunkRows < m.Rows; k++ {
		if err := e.st.Put(store.KeyGraphChunk("g", graphViewID(graphViewAll), m.Gen, k), "junk", 0); err != nil {
			t.Fatal(err)
		}
	}
	page(graphViewAll, 0)
	if err := e.st.Get(store.KeyGraphMeta("g", graphViewID(graphViewAll)), &m); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("corrupt entry kept: %v", err)
	}
	page(graphViewAll, 0)
	if b, _ := e.counts(); b != 3 {
		t.Fatalf("after corruption: %d builds", b)
	}
	e.sameAsFresh(t, graphViewAll)

	// A push nobody announced: the stored rows are for the old tips, so the
	// next page must not be served from them as they are, but from the
	// extended index (which needn't match a fresh layout row for row).
	e.setRef(t, "refs/heads/main", e.commit(t, "unannounced", e.ref(t, "refs/heads/main")))
	r, tips := e.open(t), e.tips(t, graphViewAll)
	got, _, err := e.s.graphPage(ctx, r, "g", graphViewAll, tips, 0, commitsPerPage)
	if err != nil || got[0].Commit.Message != "unannounced" {
		t.Fatalf("top row after a push: %v", err)
	}
	if b, x := e.counts(); b != 3 || x != 1 {
		t.Fatalf("after a push: builds=%d extends=%d", b, x)
	}
}

func TestGraphIndexTTL(t *testing.T) {
	defer func(d time.Duration) { graphTTL = d }(graphTTL)
	graphTTL = time.Second
	e := newGraphEnv(t)
	e.setRef(t, "refs/heads/main", e.commit(t, "one"))
	e.refresh(t, graphViewAll)
	m := e.meta(t, graphViewAll)
	time.Sleep(2100 * time.Millisecond)
	var v any
	for _, key := range [][]byte{store.KeyGraphMeta("g", graphViewID(graphViewAll)), store.KeyGraphChunk("g", graphViewID(graphViewAll), m.Gen, 0)} {
		if err := e.st.Get(key, &v); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s outlived its TTL: %v", key, err)
		}
	}
}

// TestGraphIndexPushes pushes fast-forwards, new branches (some forking
// deep in the history), merges and tags, and checks each extends the index
// without a rebuild and keeps every graph invariant. A force push and a
// branch delete rebuild, giving exactly a fresh layout.
func TestGraphIndexPushes(t *testing.T) {
	e := newGraphEnv(t)
	e.load(t, gittest.Build(t, memory.NewStorage(), gittest.Options{Seed: 11, MainLen: 30, MaxDepth: 3, BranchPct: 30}).Repo)
	views := []string{graphViewAll, "ref:refs/heads/main"}
	for _, v := range views {
		e.refresh(t, v)
	}
	rng := rand.New(rand.NewPCG(3, 4))
	branches := []string{"refs/heads/main"}
	for step := range 60 {
		commits, _ := e.stored(t, graphViewAll)
		old := commits[rng.IntN(len(commits))].Hash
		switch kind := rng.IntN(5); kind {
		case 0, 1: // fast-forward a branch by a few commits
			b := branches[rng.IntN(len(branches))]
			h := e.ref(t, b)
			for range 1 + rng.IntN(3) {
				h = e.commit(t, fmt.Sprintf("step %d on %s", step, b), h)
			}
			e.setRef(t, b, h)
		case 2: // a new branch off any commit
			b := fmt.Sprintf("refs/heads/b%d", step)
			e.setRef(t, b, e.commit(t, fmt.Sprintf("step %d: fork", step), old))
			branches = append(branches, b)
		case 3: // merge a branch (or any commit) into main
			other := e.ref(t, branches[rng.IntN(len(branches))])
			if rng.IntN(2) == 0 {
				other = old
			}
			main := e.ref(t, "refs/heads/main")
			if other == main {
				continue
			}
			e.setRef(t, "refs/heads/main", e.commit(t, fmt.Sprintf("step %d: merge", step), main, other))
		case 4: // tag an existing commit
			e.setRef(t, fmt.Sprintf("refs/tags/t%d", step), old)
		}
		b0, x0 := e.counts()
		for _, v := range views {
			e.refresh(t, v)
		}
		if b1, x1 := e.counts(); b1 != b0 || x1 < x0 {
			t.Fatalf("step %d: builds %d→%d, extends %d→%d", step, b0, b1, x0, x1)
		}
		for _, v := range views {
			e.stored(t, v)
		}
	}

	if _, x := e.counts(); x < 50 {
		t.Fatalf("only %d extensions", x)
	}

	// Force-push main to a new commit off its grandparent's history.
	b0, _ := e.counts()
	main := e.ref(t, "refs/heads/main")
	c, _ := e.open(t).CommitObject(main)
	e.setRef(t, "refs/heads/main", e.commit(t, "rewritten", c.ParentHashes[0]))
	e.refresh(t, "ref:refs/heads/main")
	e.refresh(t, graphViewAll)
	if b, _ := e.counts(); b != b0+2 {
		t.Fatalf("force push: %d builds, want %d", b, b0+2)
	}
	e.sameAsFresh(t, "ref:refs/heads/main")
	e.sameAsFresh(t, graphViewAll)

	// Deleting a branch rebuilds "all".
	if err := e.w.Storer.RemoveReference(plumbing.ReferenceName(branches[len(branches)-1])); err != nil {
		t.Fatal(err)
	}
	e.refresh(t, graphViewAll)
	if b, _ := e.counts(); b != b0+3 {
		t.Fatalf("branch delete: %d builds", b)
	}
	e.sameAsFresh(t, graphViewAll)
}

// TestGraphIndexFastForwardChunks: a fast-forward reads and rewrites only
// the top chunk, and walks only the new commits.
func TestGraphIndexFastForwardChunks(t *testing.T) {
	e := newGraphEnv(t)
	var h plumbing.Hash
	for i := range 2500 {
		var parents []plumbing.Hash
		if i > 0 {
			parents = append(parents, h)
		}
		h = e.commit(t, fmt.Sprint(i), parents...)
	}
	e.setRef(t, "refs/heads/main", h)
	view := "ref:refs/heads/main"
	e.refresh(t, view)
	before := e.meta(t, view)
	chunk := func(gen string, k int) string {
		var ch graphChunk
		if err := e.st.Get(store.KeyGraphChunk("g", graphViewID(view), gen, k), &ch); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(ch)
	}
	old := []string{chunk(before.Gen, 0), chunk(before.Gen, 1), chunk(before.Gen, 2)}

	for range 3 {
		h = e.commit(t, "new", h)
	}
	e.setRef(t, "refs/heads/main", h)
	e.refresh(t, view)
	after := e.meta(t, view)
	if b, x := e.counts(); b != 1 || x != 1 || after.Gen != before.Gen || after.Rows != 2503 {
		t.Fatalf("builds=%d extends=%d gen %s→%s rows=%d", b, x, before.Gen, after.Gen, after.Rows)
	}
	if chunk(after.Gen, 0) != old[0] || chunk(after.Gen, 1) != old[1] {
		t.Error("a fast-forward rewrote old chunks")
	}
	if chunk(after.Gen, 2) == old[2] {
		t.Error("the top chunk wasn't updated")
	}
	commits, cells := e.stored(t, view)
	// The old tip, a lane start before, now has the new commits' lane
	// coming in from the top.
	if commits[0].Hash != h || lanesOf(cells[3].In) == nil {
		t.Errorf("top rows: %s, old tip %q", commits[0].Message, cells[3].encode())
	}
}

// TestGraphIndexSharedBuild: concurrent requests for one view share a build.
func TestGraphIndexSharedBuild(t *testing.T) {
	e := newGraphEnv(t)
	e.load(t, gittest.Build(t, memory.NewStorage(), gittest.Options{Seed: 5, MainLen: 40, MaxDepth: 3}).Repo)
	a := e.s.graphs.refresh(e.s, "g", graphViewAll)
	b := e.s.graphs.refresh(e.s, "g", graphViewAll)
	<-a
	<-b
	if a != b {
		t.Error("second refresh started its own build")
	}
	if n, _ := e.counts(); n != 1 {
		t.Errorf("%d builds", n)
	}
}

// A graph page for a client that has gone away isn't a server error.
func TestGraphClientGone(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/repo/demo/commits", nil)
	rec := httptest.NewRecorder()
	f.srv.Config.Handler.ServeHTTP(rec, req)
	if rec.Code == http.StatusInternalServerError {
		t.Errorf("cancelled request answered 500: %.200q", rec.Body.String())
	}
}

// TestGraphIndexListen: a push event extends cached views in the background.
func TestGraphIndexListen(t *testing.T) {
	e := newGraphEnv(t)
	h := e.commit(t, "one")
	e.setRef(t, "refs/heads/main", h)
	e.refresh(t, graphViewAll)
	bus := events.NewBus(nil, nil)
	sub := bus.Subscribe("graph", 8)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.s.Listen(ctx, sub); close(done) }()
	defer func() { cancel(); <-done }()

	e.setRef(t, "refs/heads/main", e.commit(t, "two", h))
	ev, _ := events.New(events.TypePush, "g", events.Actor{}, events.PushData{})
	if _, err := bus.Publish(ev); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); e.meta(t, graphViewAll).Rows != 2; {
		if time.Now().After(deadline) {
			t.Fatal("push event didn't update the index")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if b, x := e.counts(); b != 1 || x != 1 {
		t.Errorf("builds=%d extends=%d", b, x)
	}
	if !slices.Equal(e.meta(t, graphViewAll).Tips, tipStrings(e.tips(t, graphViewAll))) {
		t.Error("tips not updated")
	}
}
