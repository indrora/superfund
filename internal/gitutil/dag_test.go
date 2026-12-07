package gitutil

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/indrora/superfund/internal/gitutil/gittest"
)

// buildDAG generates a repository on disk, so the git command can be asked
// the same questions.
//
// The history is built in memory and written out as a single pack: building
// straight onto disk writes thousands of loose objects, which took seconds
// per history (most of this file's run time) and made every later read slow.
func buildDAG(t *testing.T, opts gittest.Options) (*gittest.DAG, string) {
	t.Helper()
	mem := memory.NewStorage()
	dag := gittest.Build(t, mem, opts)

	dir := t.TempDir()
	st := filesystem.NewStorage(osfs.New(dir), cache.NewObjectLRUDefault())
	if _, err := git.Init(st, nil); err != nil {
		t.Fatal(err)
	}
	var objs []plumbing.Hash
	iter, err := mem.IterEncodedObjects(plumbing.AnyObject)
	if err != nil {
		t.Fatal(err)
	}
	if err := iter.ForEach(func(o plumbing.EncodedObject) error {
		objs = append(objs, o.Hash())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pw, err := st.PackfileWriter()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := packfile.NewEncoder(pw, mem, false).Encode(objs, 0); err != nil {
		t.Fatal(err)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	refs, err := mem.IterReferences()
	if err != nil {
		t.Fatal(err)
	}
	if err := refs.ForEach(st.SetReference); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Query through the same opener the server reads with.
	r, closeRepo, err := OpenSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeRepo() })
	dag.Repo = r
	return dag, dir
}

func gitLines(t *testing.T, dir string, args ...string) []string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.Fields(string(out))
}

// TestSyntheticHistories checks PathLog and WalkCommits against git on
// generated histories with branches nested 2 to 6 deep that end in merges,
// rebases and dead ends.
func TestSyntheticHistories(t *testing.T) {
	if testing.Short() {
		t.Skip("runs git once per path; skipped with -short")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	for depth := 2; depth <= 6; depth++ {
		t.Run(fmt.Sprintf("depth%d", depth), func(t *testing.T) {
			// Deeper nesting multiplies the commits; a shorter main keeps
			// every case in the hundreds.
			dag, dir := buildDAG(t, gittest.Options{Seed: uint64(depth) * 7919, MainLen: 60 / depth, MaxDepth: depth, BranchPct: 35})
			t.Logf("%d commits, %d merges, %d rebases, %d dead ends, nesting %d, %d refs",
				dag.Commits, dag.Merges, dag.Rebases, dag.Dead, dag.Depth, len(dag.Tips))
			if dag.Commits < 100 || dag.Merges == 0 || dag.Rebases == 0 || dag.Dead == 0 || dag.Depth < 2 {
				t.Fatalf("history too tame to be a test: %+v", dag)
			}
			ctx := context.Background()
			st := dag.Repo.Storer

			// Every commit reachable from every ref, in git's date order.
			var tips []string
			for _, h := range dag.Tips {
				tips = append(tips, h.String())
			}
			want := gitLines(t, dir, append([]string{"rev-list", "--date-order"}, tips...)...)
			var got []string
			if err := WalkCommits(ctx, st, dag.Tips, nil, func(c *object.Commit) error {
				got = append(got, c.Hash.String())
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if strings.Join(got, " ") != strings.Join(want, " ") {
				t.Fatalf("WalkCommits: %d commits, git rev-list --date-order: %d (or a different order)", len(got), len(want))
			}

			// The history of every file and directory, and of a path that
			// never existed, matches `git log -- path` exactly, in order.
			paths := append(append(append([]string{}, dag.Paths...), dag.Dirs...), "never/existed")
			for _, p := range paths {
				want := gitLines(t, dir, "log", "--format=%H", dag.Main.String(), "--", p)
				var got []string
				_, complete, err := PathLog(ctx, st, dag.Main, p, 1<<20, func(c *object.Commit) error {
					got = append(got, c.Hash.String())
					return nil
				})
				if err != nil || !complete {
					t.Fatalf("%s: complete=%v err=%v", p, complete, err)
				}
				if strings.Join(got, " ") != strings.Join(want, " ") {
					t.Errorf("%s: PathLog %d commits, git log %d (or a different order)", p, len(got), len(want))
				}
			}

			// A scan limit stops the walk and says so.
			if n, complete, err := PathLog(ctx, st, dag.Main, "README", 10, func(*object.Commit) error { return nil }); err != nil || complete || n != 10 {
				t.Errorf("limited PathLog: scanned %d complete=%v err=%v", n, complete, err)
			}
		})
	}
}

// TestSyntheticSameTimestamps: with runs of commits sharing a timestamp,
// the date order must still put every child before its parents, and path
// history must list the same commits git does.
func TestSyntheticSameTimestamps(t *testing.T) {
	if testing.Short() {
		t.Skip("runs git once per path; skipped with -short")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dag, dir := buildDAG(t, gittest.Options{Seed: 42, MainLen: 15, MaxDepth: 4, BranchPct: 35, SameTime: true})
	ctx := context.Background()
	var all []*object.Commit
	_ = WalkCommits(ctx, dag.Repo.Storer, dag.Tips, nil, func(c *object.Commit) error {
		all = append(all, c)
		return nil
	})
	order := DateOrder(all)
	pos := map[plumbing.Hash]int{}
	for i, c := range order {
		pos[c.Hash] = i
	}
	for _, c := range order {
		for _, p := range c.ParentHashes {
			if pos[p] <= pos[c.Hash] {
				t.Fatalf("parent %s sorted before child %s", p, c.Hash)
			}
		}
	}
	for _, p := range append(append([]string{}, dag.Paths...), dag.Dirs...) {
		want := map[string]bool{}
		for _, h := range gitLines(t, dir, "log", "--format=%H", dag.Main.String(), "--", p) {
			want[h] = true
		}
		n := 0
		_, _, err := PathLog(ctx, dag.Repo.Storer, dag.Main, p, 1<<20, func(c *object.Commit) error {
			if !want[c.Hash.String()] {
				t.Errorf("%s: PathLog lists %s, git log doesn't", p, c.Hash)
			}
			n++
			return nil
		})
		if err != nil || n != len(want) {
			t.Errorf("%s: PathLog %d commits, git log %d (err %v)", p, n, len(want), err)
		}
	}
}
