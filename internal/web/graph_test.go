package web

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/indrora/superfund/internal/gitutil/gittest"
)

// dag builds commits in a memory repo. parents[i] lists the indexes of
// commit i's parents (all < i); commit i is one minute newer than i-1.
func dag(t *testing.T, parents [][]int, sameTime ...bool) (*git.Repository, []plumbing.Hash) {
	t.Helper()
	st := memory.NewStorage()
	r, err := git.Init(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	empty := object.Tree{}
	tobj := st.NewEncodedObject()
	_ = empty.Encode(tobj)
	treeHash, _ := st.SetEncodedObject(tobj)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hashes := make([]plumbing.Hash, len(parents))
	for i, ps := range parents {
		when := base.Add(time.Duration(i) * time.Minute)
		if len(sameTime) > 0 && sameTime[0] {
			when = base // scripted commits: one timestamp for all
		}
		sig := object.Signature{Name: "T", Email: "t@example.com", When: when}
		c := object.Commit{Author: sig, Committer: sig, Message: fmt.Sprintf("c%d", i), TreeHash: treeHash}
		for _, p := range ps {
			c.ParentHashes = append(c.ParentHashes, hashes[p])
		}
		obj := st.NewEncodedObject()
		if err := c.Encode(obj); err != nil {
			t.Fatal(err)
		}
		if hashes[i], err = st.SetEncodedObject(obj); err != nil {
			t.Fatal(err)
		}
	}
	return r, hashes
}

// ends returns the x positions where a row's lines touch its top and its
// bottom edge.
func ends(row graphRow) (top, bottom []int) {
	for _, l := range row.Lines {
		nums := strings.FieldsFunc(l.D, func(r rune) bool { return !(r >= '0' && r <= '9' || r == '-') })
		v := make([]int, len(nums))
		for i, n := range nums {
			v[i], _ = strconv.Atoi(n)
		}
		x1, y1 := v[0], v[1]
		var x2, y2 int
		if strings.Contains(l.D, "V") { // "M x y V y2"
			x2, y2 = x1, v[2]
		} else {
			x2, y2 = v[len(v)-2], v[len(v)-1]
		}
		if y1 == -1 {
			top = append(top, x1)
		}
		if y2 == graphRowH+1 {
			bottom = append(bottom, x2)
		}
	}
	return uniq(top), uniq(bottom)
}

func uniq(xs []int) []int {
	sort.Ints(xs)
	var out []int
	for i, x := range xs {
		if i == 0 || x != xs[i-1] {
			out = append(out, x)
		}
	}
	return out
}

// checkContinuity: every line leaving a row's bottom must enter the next
// row's top at the same x, and vice versa; nothing leaves the last row.
func checkContinuity(t *testing.T, rows []graphRow) {
	t.Helper()
	for i := 0; i+1 < len(rows); i++ {
		_, b := ends(rows[i])
		tp, _ := ends(rows[i+1])
		if fmt.Sprint(b) != fmt.Sprint(tp) {
			t.Fatalf("rows %d→%d (%s→%s): bottom %v, next top %v", i, i+1,
				rows[i].Commit.Message, rows[i+1].Commit.Message, b, tp)
		}
	}
	if len(rows) > 0 {
		if _, b := ends(rows[len(rows)-1]); len(b) > 0 {
			t.Fatalf("last row leaves lanes open at %v", b)
		}
	}
	if len(rows) > 0 {
		if tp, _ := ends(rows[0]); len(tp) > 0 {
			t.Fatalf("first row has lines from above at %v", tp)
		}
	}
}

func TestGraphMergeAndFork(t *testing.T) {
	// 0 ← 1 ← 3(merge 1,2)
	//   ↖ 2 ↙
	r, h := dag(t, [][]int{{}, {0}, {0}, {1, 2}})
	rows, more, err := graphPage(context.Background(), r, []plumbing.Hash{h[3]}, 0, 50, nil)
	if err != nil || more {
		t.Fatal(err, more)
	}
	if len(rows) != 4 || rows[0].Commit.Hash != h[3] || rows[3].Commit.Hash != h[0] {
		t.Fatalf("order: %v", rows)
	}
	if !rows[0].Merge || rows[1].Merge {
		t.Error("merge flag")
	}
	if rows[0].Width != 2*graphLaneW {
		t.Errorf("merge row width = %d", rows[0].Width)
	}
	// The root collapses back to a single lane.
	if _, b := ends(rows[2]); len(b) != 1 {
		t.Errorf("lanes before the root: %v", b)
	}
	checkContinuity(t, rows)
}

func TestGraphRandomDAG(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for trial := range 20 {
		n := 60 + rng.IntN(60)
		parents := make([][]int, n)
		for i := 1; i < n; i++ {
			parents[i] = []int{i - 1 - rng.IntN(min(i, 4))}
			if rng.IntN(5) == 0 && i > 2 { // a merge
				if p := rng.IntN(i); p != parents[i][0] {
					parents[i] = append(parents[i], p)
				}
			}
			if rng.IntN(15) == 0 { // an octopus
				if p := rng.IntN(i); p != parents[i][0] {
					parents[i] = append(parents[i], p)
				}
			}
		}
		r, h := dag(t, parents, trial%2 == 1)
		// Every commit with no children is a tip, as with ?all=1.
		hasChild := map[int]bool{}
		for _, ps := range parents {
			for _, p := range ps {
				hasChild[p] = true
			}
		}
		var tips []plumbing.Hash
		for i := range n {
			if !hasChild[i] {
				tips = append(tips, h[i])
			}
		}
		rows, _, err := graphPage(context.Background(), r, tips, 0, 1000, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != n {
			t.Fatalf("trial %d: %d rows for %d commits", trial, len(rows), n)
		}
		checkContinuity(t, rows)
		// Children always come before their parents, even with equal
		// timestamps.
		pos := map[plumbing.Hash]int{}
		for i, row := range rows {
			pos[row.Commit.Hash] = i
		}
		for i, ps := range parents {
			for _, p := range ps {
				if pos[h[i]] > pos[h[p]] {
					t.Fatalf("trial %d: c%d listed after its parent c%d", trial, i, p)
				}
			}
		}

		// Paging gives the same rows as one long page.
		p2, more, _ := graphPage(context.Background(), r, tips, 20, 20, nil)
		if !more || len(p2) != 20 {
			t.Fatalf("page 2: %d rows, more=%v", len(p2), more)
		}
		for i := range p2 {
			if p2[i].Commit.Hash != rows[20+i].Commit.Hash || fmt.Sprint(p2[i].Lines) != fmt.Sprint(rows[20+i].Lines) {
				t.Fatalf("trial %d: paged row %d differs", trial, i)
			}
		}
	}
}

func TestRefLabels(t *testing.T) {
	m := refLabels([]refInfo{{Name: "main", Query: "main", Hash: "aa", Head: true}, {Name: "dev", Hash: "bb"}},
		[]refInfo{{Name: "v1", Query: "refs/tags/v1", Hash: "aa"}})
	if got := fmt.Sprint(m["aa"]); got != "[{main head main} {v1 tag refs/tags/v1}]" {
		t.Errorf("aa = %s", got)
	}
	if got := tipsOf([]refInfo{{Hash: "aa"}}, []refInfo{{Hash: "aa"}, {Hash: "bb"}}); len(got) != 2 {
		t.Errorf("tips = %v", got)
	}
}

// TestGraphSyntheticHistories lays out generated histories (branches nested
// 2 to 6 deep, merged, rebased or abandoned; internal/gitutil/gittest) and
// checks the graph is continuous, lists children before parents, and pages
// to exactly the rows of one long page.
func TestGraphSyntheticHistories(t *testing.T) {
	for depth := 2; depth <= 6; depth++ {
		t.Run(fmt.Sprintf("depth%d", depth), func(t *testing.T) {
			dag := gittest.Build(t, memory.NewStorage(), gittest.Options{Seed: uint64(depth) * 104729, MainLen: 60 / depth, MaxDepth: depth, BranchPct: 35, SameTime: depth%2 == 0})
			all, more, err := graphPage(context.Background(), dag.Repo, dag.Tips, 0, 100_000, nil)
			if err != nil || more {
				t.Fatalf("graphPage: more=%v err=%v", more, err)
			}
			if len(all) < 100 {
				t.Fatalf("only %d commits", len(all))
			}
			t.Logf("%d commits", len(all))
			checkContinuity(t, all)
			pos := map[plumbing.Hash]int{}
			for i, row := range all {
				pos[row.Commit.Hash] = i
			}
			for _, row := range all {
				for _, p := range row.Commit.ParentHashes {
					if pos[p] <= pos[row.Commit.Hash] {
						t.Fatalf("parent %s listed before child %s", p, row.Commit.Hash)
					}
				}
			}
			for skip := 0; skip < len(all); skip += commitsPerPage {
				page, more, err := graphPage(context.Background(), dag.Repo, dag.Tips, skip, commitsPerPage, nil)
				if err != nil {
					t.Fatal(err)
				}
				if wantMore := skip+commitsPerPage < len(all); more != wantMore {
					t.Fatalf("page at %d: more=%v", skip, more)
				}
				for i := range page {
					if page[i].Commit.Hash != all[skip+i].Commit.Hash || fmt.Sprint(page[i].Lines) != fmt.Sprint(all[skip+i].Lines) {
						t.Fatalf("page at %d, row %d differs from the long page", skip, i)
					}
				}
			}
		})
	}
}
