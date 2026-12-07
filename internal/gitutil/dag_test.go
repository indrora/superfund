package gitutil

import (
	"context"
	"math/rand/v2"
	"os/exec"
	"slices"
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

// samplePaths picks n of the history's files and directories, the same ones
// for the same seed, plus a path that never existed. Each path costs a git
// process; a sample catches the same simplification and ordering mistakes
// as checking all few dozen paths of every history, in a third of the time.
func samplePaths(dag *gittest.DAG, seed uint64, n int) []string {
	all := append(append([]string{}, dag.Paths...), dag.Dirs...)
	rng := rand.New(rand.NewPCG(seed, 0x5eed))
	rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	if len(all) > n {
		all = all[:n]
	}
	return append(all, "never/existed")
}

// TestSyntheticHistories checks PathLog, WalkCommits and DateOrder against
// git on generated histories with branches nested 2, 4 and 6 deep that end
// in merges, rebases and dead ends, and on one whose commits come in runs
// sharing a timestamp (scripted commits, skewed clocks).
func TestSyntheticHistories(t *testing.T) {
	if testing.Short() {
		t.Skip("runs git once per sampled path; skipped with -short")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	for _, tc := range []struct {
		name string
		opts gittest.Options
	}{
		// Deeper nesting multiplies the commits; a shorter main keeps
		// every case in the hundreds.
		{"depth2", gittest.Options{Seed: 2 * 7919, MainLen: 60 / 2, MaxDepth: 2, BranchPct: 35}},
		{"depth4", gittest.Options{Seed: 4 * 7919, MainLen: 60 / 4, MaxDepth: 4, BranchPct: 35}},
		{"depth6", gittest.Options{Seed: 6 * 7919, MainLen: 60 / 6, MaxDepth: 6, BranchPct: 35}},
		{"sametime", gittest.Options{Seed: 42, MainLen: 15, MaxDepth: 4, BranchPct: 35, SameTime: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dag, dir := buildDAG(t, tc.opts)
			t.Logf("%d commits, %d merges, %d rebases, %d dead ends, nesting %d, %d refs",
				dag.Commits, dag.Merges, dag.Rebases, dag.Dead, dag.Depth, len(dag.Tips))
			if dag.Commits < 100 || dag.Merges == 0 || dag.Rebases == 0 || dag.Dead == 0 || dag.Depth < 2 {
				t.Fatalf("history too tame to be a test: %+v", dag)
			}
			ctx := context.Background()
			st := dag.Repo.Storer

			var all []*object.Commit
			if err := WalkCommits(ctx, st, dag.Tips, nil, func(c *object.Commit) error {
				all = append(all, c)
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			// DateOrder puts every child before its parents, even when
			// timestamps can't tell them apart.
			order := DateOrder(all)
			if len(order) != len(all) {
				t.Fatalf("DateOrder returned %d of %d commits", len(order), len(all))
			}
			pos := map[plumbing.Hash]int{}
			for i, c := range order {
				pos[c.Hash] = i
			}
			for _, c := range order {
				for _, p := range c.ParentHashes {
					if pos[p] <= pos[c.Hash] {
						t.Fatalf("DateOrder: parent %s sorted before child %s", p, c.Hash)
					}
				}
			}

			// With distinct timestamps, WalkCommits visits every commit
			// reachable from every ref in exactly git's date order. (With
			// ties, git breaks them by its own queue order; only the set is
			// comparable, and DateOrder above covers the ordering.)
			var tips []string
			for _, h := range dag.Tips {
				tips = append(tips, h.String())
			}
			want := gitLines(t, dir, append([]string{"rev-list", "--date-order"}, tips...)...)
			got := make([]string, len(all))
			for i, c := range all {
				got[i] = c.Hash.String()
			}
			if tc.opts.SameTime {
				want, got = sortedCopy(want), sortedCopy(got)
			}
			if strings.Join(got, " ") != strings.Join(want, " ") {
				t.Fatalf("WalkCommits: %d commits, git rev-list --date-order: %d (or a different order)", len(got), len(want))
			}

			// The history of a sample of files and directories, and of a
			// path that never existed, matches `git log -- path`: exactly,
			// in order, unless timestamps tie, and then as a set.
			for _, p := range samplePaths(dag, tc.opts.Seed, 10) {
				want := gitLines(t, dir, "log", "--format=%H", dag.Main.String(), "--", p)
				var got []string
				_, complete, err := PathLog(ctx, st, dag.Main, p, 1<<20, func(c *object.Commit) error {
					got = append(got, c.Hash.String())
					return nil
				})
				if err != nil || !complete {
					t.Fatalf("%s: complete=%v err=%v", p, complete, err)
				}
				if tc.opts.SameTime {
					want, got = sortedCopy(want), sortedCopy(got)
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

func sortedCopy(s []string) []string {
	out := append([]string{}, s...)
	slices.Sort(out)
	return out
}
