package mirror

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/githost"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
	"github.com/indrora/superfund/internal/web"
)

// env is an upstream Superfund served over HTTP plus a local mirror repo.
type env struct {
	t        *testing.T
	upstream *git.Repository
	url      string
	local    *git.Repository
	repos    *repo.Manager // the local side, for Service tests
	store    *store.Store
	state    State
	clock    time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	logger := log.New(io.Discard)
	newManager := func() (*repo.Manager, *store.Store) {
		st, err := store.Open("", logger)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		m, err := repo.NewManager(t.TempDir(), st, logger)
		if err != nil {
			t.Fatal(err)
		}
		return m, st
	}

	upRepos, upStore := newManager()
	if _, err := upRepos.Create("up", repo.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	evlog := events.NewLog(upStore, 0, func(string) bool { return true })
	bus := events.NewBus(evlog, logger)
	t.Cleanup(bus.Close)
	cfg := config.Default()
	srv, err := web.New(web.Options{
		Repos: upRepos, Git: &githost.Service{Repos: upRepos, Bus: bus, Log: logger},
		Events: evlog, Config: func() *config.Config { return cfg }, Log: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	up, err := upRepos.Open("up")
	if err != nil {
		t.Fatal(err)
	}

	localRepos, localStore := newManager()
	if _, err := localRepos.Create("mirror", repo.CreateOptions{Mirror: true}); err != nil {
		t.Fatal(err)
	}
	local, err := localRepos.Open("mirror")
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, upstream: up, url: hs.URL + "/repo/up.git", local: local,
		repos: localRepos, store: localStore,
		clock: time.Date(2026, 3, 4, 5, 6, 0, 0, time.UTC)}
}

// commit writes a commit with one file to the upstream.
func (e *env) commit(msg string, parent plumbing.Hash, when time.Time) plumbing.Hash {
	e.t.Helper()
	st := e.upstream.Storer
	store := func(o plumbing.EncodedObject) plumbing.Hash {
		h, err := st.SetEncodedObject(o)
		if err != nil {
			e.t.Fatal(err)
		}
		return h
	}
	blob := st.NewEncodedObject()
	blob.SetType(plumbing.BlobObject)
	w, _ := blob.Writer()
	_, _ = io.WriteString(w, msg+"\n")
	_ = w.Close()
	bh := store(blob)
	to := st.NewEncodedObject()
	if err := (&object.Tree{Entries: []object.TreeEntry{{Name: "file.txt", Mode: filemode.Regular, Hash: bh}}}).Encode(to); err != nil {
		e.t.Fatal(err)
	}
	th := store(to)
	sig := object.Signature{Name: "U", Email: "u@example.com", When: when}
	c := &object.Commit{Author: sig, Committer: sig, Message: msg, TreeHash: th}
	if !parent.IsZero() {
		c.ParentHashes = []plumbing.Hash{parent}
	}
	co := st.NewEncodedObject()
	if err := c.Encode(co); err != nil {
		e.t.Fatal(err)
	}
	return store(co)
}

func (e *env) setUp(ref string, h plumbing.Hash) {
	e.t.Helper()
	if err := e.upstream.Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName(ref), h)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) delUp(ref string) {
	e.t.Helper()
	if err := e.upstream.Storer.RemoveReference(plumbing.ReferenceName(ref)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) sync(m config.MirrorConfig) events.MirrorSyncData {
	e.t.Helper()
	m.Upstream = e.url
	res, err := Sync(context.Background(), e.local, m, nil, &e.state, nil, e.clock)
	if err != nil {
		e.t.Fatalf("sync: %v", err)
	}
	return res
}

// refs lists the local mirror's refs as "short=sha7".
func (e *env) refs() map[string]string {
	out := map[string]string{}
	iter, _ := e.local.References()
	_ = iter.ForEach(func(r *plumbing.Reference) error {
		if r.Type() == plumbing.HashReference {
			out[r.Name().String()] = r.Hash().String()[:7]
		}
		return nil
	})
	return out
}

func (e *env) head() string {
	r, err := e.local.Storer.Reference(plumbing.HEAD)
	if err != nil {
		return ""
	}
	return r.Target().Short()
}

func TestSyncNeverLosesAnything(t *testing.T) {
	e := newEnv(t)
	t0 := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	a := e.commit("a", plumbing.ZeroHash, t0)
	b := e.commit("b", a, t0.Add(time.Hour))
	e.setUp("refs/heads/main", a)
	e.setUp("refs/heads/dev", b)
	e.setUp("refs/heads/gone-soon", b)
	e.setUp("refs/tags/v1", a)
	e.setUp("refs/tags/v0", a)

	m := config.MirrorConfig{Timestamp: true, TimestampBranch: []string{"main"}}
	res := e.sync(m)
	if len(res.Added) != 5 || res.Head != "" && res.Head != "main" {
		t.Fatalf("first sync: %+v", res)
	}
	refs := e.refs()
	want := map[string]plumbing.Hash{
		"refs/heads/main": a, "refs/heads/dev": b, "refs/heads/gone-soon": b,
		"refs/tags/v1": a, "refs/tags/v0": a,
		"refs/heads/main-2026-01-02-03-04": a, // timestamp ref: the tip's committer date
	}
	for ref, h := range want {
		if refs[ref] != h.String()[:7] {
			t.Errorf("%s = %q, want %s", ref, refs[ref], h.String()[:7])
		}
	}
	for ref := range refs {
		if strings.HasPrefix(ref, "refs/superfund/") {
			t.Errorf("staging ref left behind: %s", ref)
		}
	}
	if e.head() != "main" {
		t.Errorf("HEAD = %s", e.head())
	}

	// Nothing changed upstream: nothing changes here, and the timestamp ref
	// is not mistaken for a branch deleted upstream.
	e.clock = e.clock.Add(time.Hour)
	if res := e.sync(m); res.Changed() {
		t.Fatalf("no-op sync changed things: %+v", res)
	}

	// Upstream: main fast-forwards, dev is rewritten, gone-soon is deleted,
	// v1 moves, v0 is deleted.
	c := e.commit("c", a, t0.Add(2*time.Hour))
	d := e.commit("d", a, t0.Add(3*time.Hour)) // not a descendant of b
	e.setUp("refs/heads/main", c)
	e.setUp("refs/heads/dev", d)
	e.delUp("refs/heads/gone-soon")
	e.setUp("refs/tags/v1", c)
	e.delUp("refs/tags/v0")
	e.clock = time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	res = e.sync(m)
	ts := "2026-03-04-12-00"
	refs = e.refs()
	want = map[string]plumbing.Hash{
		"refs/heads/main":                    c,
		"refs/heads/dev":                     d,
		"refs/heads/dev-rewritten-" + ts:     b,
		"refs/heads/gone-soon-deleted-" + ts: b,
		"refs/tags/v1":                       c,
		"refs/tags/v1-moved-" + ts:           a,
		"refs/tags/v0-deleted-" + ts:         a,
		"refs/heads/main-2026-01-02-05-04":   c, // new timestamp for main's new tip
		"refs/heads/main-2026-01-02-03-04":   a, // the old one stays
	}
	for ref, h := range want {
		if refs[ref] != h.String()[:7] {
			t.Errorf("%s = %q, want %s", ref, refs[ref], h.String()[:7])
		}
	}
	for _, gone := range []string{"refs/heads/gone-soon", "refs/tags/v0"} {
		if _, ok := refs[gone]; ok {
			t.Errorf("%s still exists", gone)
		}
	}
	if !slices.Equal(res.Updated, []string{"main"}) || len(res.Rewritten) != 2 || len(res.Deleted) != 2 {
		t.Errorf("result = %+v", res)
	}

	// Upstream creates a branch named like one of our preserved refs: it
	// gets the name, ours moves aside.
	e.setUp("refs/heads/dev-rewritten-"+ts, c)
	e.clock = e.clock.Add(time.Hour)
	e.sync(m)
	refs = e.refs()
	if refs["refs/heads/dev-rewritten-"+ts] != c.String()[:7] {
		t.Errorf("upstream branch didn't take its name: %v", refs)
	}
	if refs["refs/heads/dev-rewritten-"+ts+"-local-"+b.String()[:7]] != b.String()[:7] {
		t.Errorf("our preserved ref wasn't kept aside: %v", refs)
	}
	// And now it's an upstream branch: deleting it upstream preserves it.
	e.delUp("refs/heads/dev-rewritten-" + ts)
	e.clock = e.clock.Add(time.Hour)
	if res := e.sync(m); len(res.Deleted) != 1 {
		t.Errorf("deleting the taken-over branch: %+v", res)
	}
}

func TestSyncHEADAndEmptyUpstream(t *testing.T) {
	e := newEnv(t)
	// Empty upstream: refuse to do anything.
	if _, err := Sync(context.Background(), e.local, config.MirrorConfig{Upstream: e.url}, nil, &e.state, nil, e.clock); err == nil {
		t.Fatal("sync of an empty upstream succeeded")
	}

	a := e.commit("a", plumbing.ZeroHash, e.clock)
	e.setUp("refs/heads/trunk", a)
	if err := e.upstream.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/trunk")); err != nil {
		t.Fatal(err)
	}
	res := e.sync(config.MirrorConfig{})
	if res.Head != "trunk" || e.head() != "trunk" {
		t.Errorf("HEAD = %s (result %+v)", e.head(), res)
	}
}

func TestWithJitter(t *testing.T) {
	for range 100 {
		d := withJitter(10 * time.Hour)
		if d < 9*time.Hour || d > 11*time.Hour {
			t.Fatalf("jitter out of range: %v", d)
		}
	}
	if withJitter(time.Second) != time.Minute {
		t.Error("tiny cadence not clamped")
	}
}

// errInjected stands in for a crash partway through a sync.
var errInjected = errors.New("injected failure")

// failingStorer fails every write of one ref.
type failingStorer struct {
	storage.Storer
	fail plumbing.ReferenceName
}

func (f failingStorer) SetReference(r *plumbing.Reference) error {
	if r.Name() == f.fail {
		return errInjected
	}
	return f.Storer.SetReference(r)
}

// A sync that dies right after preserving a ref must already have saved
// that ref as ours. Otherwise the next sync, starting from the saved state,
// takes it for an upstream branch that was deleted and renames it.
func TestSyncCrashKeepsPreservedRefs(t *testing.T) {
	e := newEnv(t)
	a := e.commit("a", plumbing.ZeroHash, e.clock)
	b := e.commit("b", a, e.clock)
	e.setUp("refs/heads/main", a)
	e.setUp("refs/heads/dev", b)
	m := config.MirrorConfig{}
	e.sync(m)

	// dev is rewritten upstream; the sync fails when it moves dev, after
	// the old tip was preserved as dev-rewritten-<ts>.
	e.setUp("refs/heads/dev", e.commit("d", a, e.clock))
	saved := State{Preserved: maps.Clone(e.state.Preserved)} // the store's copy
	save := func(st *State) error {
		saved = State{Preserved: maps.Clone(st.Preserved)}
		return nil
	}
	crashing, err := git.Open(failingStorer{Storer: e.local.Storer, fail: "refs/heads/dev"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.clock = e.clock.Add(time.Hour)
	m.Upstream = e.url
	if _, err := Sync(context.Background(), crashing, m, nil, &e.state, save, e.clock); !errors.Is(err, errInjected) {
		t.Fatalf("crashing sync: %v", err)
	}
	kept := "refs/heads/dev-rewritten-" + e.clock.Format(stampLayout)
	if e.refs()[kept] != b.String()[:7] {
		t.Fatalf("%s not preserved before the crash: %v", kept, e.refs())
	}

	// Restart: the in-memory state is gone, only the saved one is left.
	e.state = saved
	e.clock = e.clock.Add(time.Hour)
	res := e.sync(m)
	if len(res.Deleted) != 0 {
		t.Errorf("preserved ref taken for a deleted branch: %+v", res)
	}
	if e.refs()[kept] != b.String()[:7] {
		t.Errorf("%s lost after restart: %v", kept, e.refs())
	}
}
