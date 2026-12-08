package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
	"github.com/indrora/superfund/internal/testenv"
)

type fixture struct {
	svc   *Service
	repos *repo.Manager
	st    *store.Store
	t     *testing.T
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	logger := log.New(io.Discard)
	root := t.TempDir()
	repos, st := testenv.Repos(t, root, logger)
	cfg := config.Default()
	svc, err := New(Options{Dir: filepath.Join(root, "index"), Repos: repos, Store: st,
		Config: func() *config.Config { return cfg }, Log: logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// zoekt closes unloaded shards from GC finalizers; on Windows the
		// files stay mapped (and undeletable) until those run.
		svc.searcher.Close()
		runtime.GC()
		runtime.GC()
		time.Sleep(50 * time.Millisecond)
	})
	return &fixture{svc: svc, repos: repos, st: st, t: t}
}

// commit writes files into a scratch worktree (one per repo, reused across
// calls) and fetches the result into the bare repo as branch.
func (f *fixture) commit(name, branch string, files map[string]string, when time.Time) plumbing.Hash {
	t := f.t
	t.Helper()
	if !f.repos.Exists(name) {
		if _, err := f.repos.Create(name, repo.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	wtDir := filepath.Join(f.repos.TmpDir(), "wt-"+name)
	wt, err := git.PlainOpen(wtDir)
	if err != nil {
		if wt, err = git.PlainInit(wtDir, false); err != nil {
			t.Fatal(err)
		}
	}
	w, _ := wt.Worktree()
	for p, content := range files {
		full := filepath.Join(wtDir, filepath.FromSlash(p))
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Add(p); err != nil {
			t.Fatal(err)
		}
	}
	sig := &object.Signature{Name: "T", Email: "t@example.com", When: when}
	h, err := w.Commit("commit", &git.CommitOptions{Author: sig, Committer: sig, AllowEmptyCommits: true})
	if err != nil {
		t.Fatal(err)
	}
	bare, err := git.PlainOpen(f.repos.Path(name))
	if err != nil {
		t.Fatal(err)
	}
	_ = bare.DeleteRemote("wt")
	if _, err := bare.CreateRemote(&gitconfig.RemoteConfig{Name: "wt", URLs: []string{wtDir}}); err != nil {
		t.Fatal(err)
	}
	spec := gitconfig.RefSpec("+" + h.String() + ":refs/heads/" + branch)
	if err := bare.Fetch(&git.FetchOptions{RemoteName: "wt", RefSpecs: []gitconfig.RefSpec{spec}}); err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		// Fetching by sha needs the server to allow it; fall back to the
		// worktree's HEAD branch.
		spec = gitconfig.RefSpec("+refs/heads/master:refs/heads/" + branch)
		if err := bare.Fetch(&git.FetchOptions{RemoteName: "wt", RefSpecs: []gitconfig.RefSpec{spec}}); err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
			t.Fatal(err)
		}
	}
	return h
}

// search waits (briefly) for the directory searcher to load new shards.
func (f *fixture) search(req Request, wantFiles int) *Results {
	f.t.Helper()
	var res *Results
	var err error
	for range 100 {
		res, err = f.svc.Search(context.Background(), req)
		if err != nil {
			f.t.Fatal(err)
		}
		if len(res.Files) == wantFiles {
			return res
		}
		time.Sleep(50 * time.Millisecond)
	}
	f.t.Fatalf("search %+v: got %d files, want %d", req, len(res.Files), wantFiles)
	return nil
}

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestSelectRefs(t *testing.T) {
	f := newFixture(t)
	f.commit("r", "main", map[string]string{"a": "1"}, t0)
	f.commit("r", "older", map[string]string{"a": "2"}, t0.Add(-time.Hour))
	f.commit("r", "newer", map[string]string{"a": "3"}, t0.Add(time.Hour))
	f.commit("r", "main-rewritten-2026-01-01-00-00", map[string]string{"a": "4"}, t0.Add(2*time.Hour))
	r, err := f.repos.Open("r")
	if err != nil {
		t.Fatal(err)
	}
	names := func(refs []selectedRef) string {
		var out []string
		for _, r := range refs {
			out = append(out, r.Name)
		}
		return strings.Join(out, ",")
	}
	refs, dropped, err := selectRefs(r, 64, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(refs); got != "main,main-rewritten-2026-01-01-00-00,newer,older" || dropped != 0 {
		t.Errorf("normal repo: %s (dropped %d)", got, dropped)
	}
	refs, _, _ = selectRefs(r, 64, true)
	if got := names(refs); got != "main,newer,older" {
		t.Errorf("mirror: %s", got)
	}
	refs, dropped, _ = selectRefs(r, 2, true)
	if got := names(refs); got != "main,newer" || dropped != 1 {
		t.Errorf("capped: %s (dropped %d)", got, dropped)
	}
}

func TestIndexAndSearch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.commit("alpha", "main", map[string]string{
		"main.go":    "package main\n\nfunc main() {\n\tprintln(\"needle in alpha\")\n}\n",
		"docs/x.txt": "nothing to see\n",
	}, t0)
	f.commit("alpha", "feature", map[string]string{"extra.txt": "a second needle\n"}, t0.Add(time.Hour))
	f.commit("beta", "main", map[string]string{"b.txt": "beta has a needle too\n"}, t0)

	for _, n := range []string{"alpha", "beta"} {
		if err := f.svc.IndexRepo(ctx, n, false); err != nil {
			t.Fatal(err)
		}
	}
	st, ok := f.svc.State("alpha")
	if !ok || len(st.Refs) != 2 || st.Error != "" {
		t.Fatalf("state = %+v", st)
	}

	res := f.search(Request{Query: "needle"}, 3)
	var mainGo *File
	for i := range res.Files {
		if res.Files[i].Path == "main.go" {
			mainGo = &res.Files[i]
		}
	}
	if mainGo == nil || mainGo.Repo != "alpha" {
		t.Fatalf("no alpha/main.go in %+v", res.Files)
	}
	// main.go is identical on both branches: one document, both branches.
	if strings.Join(mainGo.Branches, ",") != "main,feature" {
		t.Errorf("branches = %v", mainGo.Branches)
	}
	var hit *Line
	for ci := range mainGo.Chunks {
		for li := range mainGo.Chunks[ci].Lines {
			l := &mainGo.Chunks[ci].Lines[li]
			for _, p := range l.Parts {
				if p.Hit {
					hit = l
				}
			}
		}
	}
	if hit == nil || hit.Number != 4 {
		t.Fatalf("hit line = %+v", hit)
	}
	var joined strings.Builder
	for _, p := range hit.Parts {
		if p.Hit {
			joined.WriteString("[" + p.Text + "]")
		} else {
			joined.WriteString(p.Text)
		}
	}
	if joined.String() != "\tprintln(\"[needle] in alpha\")" {
		t.Errorf("highlighted line = %q", joined.String())
	}

	f.search(Request{Query: "needle", Repo: "beta"}, 1)
	f.search(Request{Query: "needle", Hidden: []string{"alpha"}}, 1)
	f.search(Request{Query: "needle branch:feature"}, 2) // main.go + extra.txt
	f.search(Request{Query: "needle file:\\.txt$ repo:alpha"}, 1)

	if _, err := f.svc.Search(ctx, Request{Query: "foo("}); !errors.Is(err, ErrBadQuery) {
		t.Errorf("bad query error = %v", err)
	}

	// Same refs again: nothing to do.
	before, _ := f.svc.State("alpha")
	if err := f.svc.IndexRepo(ctx, "alpha", false); err != nil {
		t.Fatal(err)
	}
	if after, _ := f.svc.State("alpha"); !after.IndexedAt.Equal(before.IndexedAt) {
		t.Error("reindexed unchanged repo")
	}

	// A changed repo is reindexed in place, while the searcher has its old
	// shard open (on Windows that file is memory-mapped).
	f.commit("beta", "main", map[string]string{"b.txt": "now it says haystack\n"}, t0.Add(time.Hour))
	if err := f.svc.IndexRepo(ctx, "beta", false); err != nil {
		t.Fatalf("reindex: %v", err)
	}
	f.search(Request{Query: "haystack"}, 1)

	f.search(Request{Query: "needle"}, 2) // beta's needle is gone
	if err := f.svc.Drop("alpha"); err != nil {
		t.Fatal(err)
	}
	f.search(Request{Query: "needle"}, 0)
	if _, ok := f.svc.State("alpha"); ok {
		t.Error("state survived Drop")
	}
}

// publish puts an event on bus, failing the test on error.
func publish(t *testing.T, bus *events.Bus, typ, name string, data any) {
	t.Helper()
	ev, err := events.New(typ, name, events.SystemActor, data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Publish(ev); err != nil {
		t.Fatal(err)
	}
}

// startWorkers runs n index workers until the test ends.
func (f *fixture) startWorkers(n int) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() { f.svc.worker(ctx) })
	}
	f.t.Cleanup(func() { cancel(); wg.Wait() })
	return ctx
}

// waitFor polls cond until it holds, failing the test after a while.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 200 {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestQueueNeverDrops: queueing more repos than any fixed buffer would hold
// (the queue used to be a 1024-entry channel that skipped the overflow)
// keeps every one, once each, and the workers drain them all.
func TestQueueNeverDrops(t *testing.T) {
	f := newFixture(t)
	const n = 3000
	for i := range n {
		f.svc.enqueueNow(fmt.Sprintf("r%04d", i), false)
	}
	// Queueing a repo again is absorbed by its queued run.
	f.svc.enqueueNow("r0000", true)
	if _, queued, _ := f.svc.QueueDepth(); queued != n {
		t.Fatalf("queued = %d, want %d", queued, n)
	}

	// None of these repos exist, so each run is quick and drops nothing.
	f.startWorkers(4)
	waitFor(t, "the queue to drain", func() bool {
		p, q, r := f.svc.QueueDepth()
		return p == 0 && q == 0 && r == 0
	})
}

// TestMissedEventsAreMadeUp: when search falls behind and the bus drops a
// push, a rename and a delete, the index still ends up matching the repos.
func TestMissedEventsAreMadeUp(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.commit("kept", "main", map[string]string{"k.txt": "needle kept\n"}, t0)
	f.commit("moved", "main", map[string]string{"m.txt": "needle moved\n"}, t0)
	f.commit("gone", "main", map[string]string{"g.txt": "needle gone\n"}, t0)
	for _, n := range []string{"kept", "moved", "gone"} {
		if err := f.svc.IndexRepo(ctx, n, false); err != nil {
			t.Fatal(err)
		}
	}
	f.search(Request{Query: "needle"}, 3)

	// A subscriber with room for one event, which nobody reads yet: an
	// unrelated event fills it, so everything after is dropped.
	bus := events.NewBus(nil, log.New(io.Discard))
	t.Cleanup(bus.Close)
	sub := bus.Subscribe("search", 1)
	publish(t, bus, events.TypeKeyAdd, "", events.KeyData{Fingerprint: "x"})

	f.commit("kept", "main", map[string]string{"k.txt": "haystack now\n"}, t0.Add(time.Hour))
	publish(t, bus, events.TypePush, "kept", events.PushData{})
	if _, err := f.repos.Rename("moved", "renamed"); err != nil {
		t.Fatal(err)
	}
	publish(t, bus, events.TypeRepoRename, "renamed", events.ChangeData{Before: "moved", After: "renamed"})
	if _, err := f.repos.Delete("gone", "test"); err != nil {
		t.Fatal(err)
	}
	publish(t, bus, events.TypeRepoDelete, "gone", nil)

	wctx := f.startWorkers(1)
	go f.svc.listen(wctx, sub)

	waitFor(t, "index to match the repos", func() bool {
		needles, err := f.svc.Search(ctx, Request{Query: "needle"})
		if err != nil {
			t.Fatal(err)
		}
		hay, err := f.svc.Search(ctx, Request{Query: "haystack"})
		if err != nil {
			t.Fatal(err)
		}
		return len(needles.Files) == 1 && needles.Files[0].Repo == "renamed" && len(hay.Files) == 1
	})
	for _, n := range []string{"moved", "gone"} {
		if _, ok := f.svc.State(n); ok {
			t.Errorf("index state for %s survived", n)
		}
	}
}

// TestSetHeadReindexes: changing the default branch moves no ref, but the
// index lists the HEAD branch first, so it must be rebuilt.
func TestSetHeadReindexes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.commit("r", "main", map[string]string{"a.txt": "needle\n"}, t0)
	f.commit("r", "dev", map[string]string{"b.txt": "other\n"}, t0.Add(time.Hour))
	if err := f.svc.IndexRepo(ctx, "r", false); err != nil {
		t.Fatal(err)
	}
	if got := f.search(Request{Query: "needle"}, 1).Files[0].Branches; strings.Join(got, ",") != "main,dev" {
		t.Fatalf("branches before = %v", got)
	}
	if err := f.repos.SetHEAD("r", "dev"); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.IndexRepo(ctx, "r", false); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.svc.State("r"); st.Head != "dev" {
		t.Fatalf("state head = %q after set-head", st.Head)
	}
	waitFor(t, "dev listed first", func() bool {
		res, err := f.svc.Search(ctx, Request{Query: "needle"})
		return err == nil && len(res.Files) == 1 && strings.Join(res.Files[0].Branches, ",") == "dev,main"
	})
}

// TestDeleteDuringBuild: a repo deleted while its index is being built,
// with the delete handled before the build finishes, keeps no index.
func TestDeleteDuringBuild(t *testing.T) {
	f := newFixture(t)
	f.commit("r", "main", map[string]string{"a.txt": "needle\n"}, t0)
	orig := buildIndex
	t.Cleanup(func() { buildIndex = orig })
	buildIndex = func(ctx context.Context, dir, name string, r *git.Repository, refs []selectedRef) (int, error) {
		// Removing the metadata is what makes a repo gone. (Delete would
		// also move the directory, which Windows refuses while the build
		// has files in it open.)
		if err := f.st.Delete(store.KeyRepoMeta(name)); err != nil {
			t.Error(err)
		}
		if err := f.svc.Drop(name); err != nil { // what the repo.delete event does
			t.Error(err)
		}
		return orig(ctx, dir, name, r, refs)
	}
	if err := f.svc.IndexRepo(context.Background(), "r", false); err != nil {
		t.Fatal(err)
	}
	if st, ok := f.svc.State("r"); ok {
		t.Errorf("state survived: %+v", st)
	}
	if names, err := indexedRepos(f.svc.opts.Dir); err != nil || names["r"] {
		t.Errorf("shards survived: %v %v", names, err)
	}
}

// TestBuildGivesWayToDelete: a delete of a repo whose index is being built
// doesn't wait out the build (which on Windows holds the repo's pack files
// open for up to indexTimeout): the build is abandoned and the delete goes
// through. Elsewhere open files never block a delete, so there is nothing
// to give way to.
func TestBuildGivesWayToDelete(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows refuses to move a directory with open files")
	}
	f := newFixture(t)
	f.commit("r", "main", map[string]string{"a.txt": "needle\n"}, t0)
	f.repos.SetBusyWait(5 * time.Second)
	orig := buildIndex
	t.Cleanup(func() { buildIndex = orig })
	started := make(chan struct{})
	buildIndex = func(ctx context.Context, dir, name string, r *git.Repository, refs []selectedRef) (int, error) {
		close(started)
		// A long build: it reads the repo (so a pack is open) and then
		// keeps going until told to stop.
		if _, err := refs[0].Commit.Tree(); err != nil {
			return 0, err
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(20 * time.Second):
			return 0, errors.New("build was never told to stop")
		}
	}
	errc := make(chan error, 1)
	go func() { errc <- f.svc.IndexRepo(context.Background(), "r", false) }()
	<-started

	if _, err := f.repos.Delete("r", "test"); err != nil {
		t.Fatalf("delete during a build: %v", err)
	}
	if err := <-errc; !errors.Is(err, repo.ErrInUse) {
		t.Errorf("build error = %v, want ErrInUse", err)
	}
	if names, err := indexedRepos(f.svc.opts.Dir); err != nil || names["r"] {
		t.Errorf("deleted repo still indexed: %v %v", names, err)
	}
}

// TestBuildAbandonedWhileDraining is TestBuildGivesWayToDelete for every
// OS: a build of a repo whose readers are being drained stops with ErrInUse.
func TestBuildAbandonedWhileDraining(t *testing.T) {
	f := newFixture(t)
	f.commit("r", "main", map[string]string{"a.txt": "needle\n"}, t0)
	orig := buildIndex
	t.Cleanup(func() { buildIndex = orig })
	var done func()
	buildIndex = func(ctx context.Context, dir, name string, r *git.Repository, refs []selectedRef) (int, error) {
		done = f.repos.HoldReaders(name) // a move starts waiting for this build
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(20 * time.Second):
			return 0, errors.New("build was never told to stop")
		}
	}
	err := f.svc.IndexRepo(context.Background(), "r", false)
	if done != nil {
		done()
	}
	if !errors.Is(err, repo.ErrInUse) {
		t.Errorf("build error = %v, want ErrInUse", err)
	}
}

// IndexStatus follows a repo from never indexed, through waiting, queued
// and indexing, to indexed.
func TestIndexStatus(t *testing.T) {
	f := newFixture(t)
	f.commit("r", "main", map[string]string{"a.txt": "needle\n"}, t0)
	if st := f.svc.IndexStatus("r"); st.Indexed || st.Queue != QueueIdle {
		t.Fatalf("fresh repo: %+v", st)
	}

	f.svc.schedule("r", false, time.Hour)
	if st := f.svc.IndexStatus("r"); st.Queue != QueueWaiting {
		t.Errorf("debouncing: queue = %q", st.Queue)
	}
	f.svc.enqueueNow("r", false) // ends the debounce
	if st := f.svc.IndexStatus("r"); st.Queue != QueueQueued {
		t.Errorf("queued: queue = %q", st.Queue)
	}
	if name, _, ok := f.svc.next(); !ok || name != "r" {
		t.Fatalf("next = %q, %v", name, ok)
	}

	// Park the build to look at the status mid-run.
	orig := buildIndex
	t.Cleanup(func() { buildIndex = orig })
	inBuild, release := make(chan struct{}), make(chan struct{})
	buildIndex = func(ctx context.Context, dir, name string, r *git.Repository, refs []selectedRef) (int, error) {
		close(inBuild)
		<-release
		return orig(ctx, dir, name, r, refs)
	}
	done := make(chan error, 1)
	go func() { done <- f.svc.IndexRepo(context.Background(), "r", false) }()
	<-inBuild
	// A change during the run queues another; the run in progress shows.
	f.svc.enqueueNow("r", false)
	if st := f.svc.IndexStatus("r"); st.Queue != QueueIndexing {
		t.Errorf("mid-build: queue = %q", st.Queue)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	st := f.svc.IndexStatus("r")
	if !st.Indexed || st.Last.IndexedAt.IsZero() || st.Last.Docs != 1 {
		t.Errorf("after the run: %+v", st)
	}
	if st.Queue != QueueQueued {
		t.Errorf("after the run, with a change queued: queue = %q", st.Queue)
	}
}
