package web

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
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

func lanesOf(segs ...[]graphSeg) []int {
	var out []int
	for _, s := range segs {
		for _, sg := range s {
			out = append(out, sg.Lane)
		}
	}
	slices.Sort(out)
	return out
}

// checkGraph checks the invariants every layout must keep, fresh or
// extended: rows join up (a row's bottom lanes are the next row's top
// lanes), no lane carries two lines into a row or out of a node, nothing enters the first
// row, a complete history leaves nothing open below the last row, every
// commit appears once, and following each line from a commit down its lane
// leads to one of its parents, with every parent below reached exactly once.
func checkGraph(t *testing.T, commits []*object.Commit, cells []graphCell, complete bool) {
	t.Helper()
	if len(commits) != len(cells) {
		t.Fatalf("%d commits, %d cells", len(commits), len(cells))
	}
	pos := map[plumbing.Hash]int{}
	for i, c := range commits {
		if _, dup := pos[c.Hash]; dup {
			t.Fatalf("row %d: commit %s listed twice", i, c.Hash)
		}
		pos[c.Hash] = i
	}
	for i, c := range cells {
		// A line from the node may merge into a lane passing by at the
		// bottom edge (both lead to the same parent, as in git's graph);
		// otherwise a lane carries one line.
		top, out := lanesOf(c.In, c.Pass), lanesOf(c.Out)
		bottom := slices.Compact(lanesOf(c.Out, c.Pass))
		if len(slices.Compact(slices.Clone(top))) != len(top) || len(slices.Compact(slices.Clone(out))) != len(out) {
			t.Fatalf("row %d (%s): a lane carries two lines: %+v", i, commits[i].Message, c)
		}
		if i == 0 && len(top) > 0 {
			t.Fatalf("first row has lines from above at %v", top)
		}
		if i+1 < len(cells) {
			if next := lanesOf(cells[i+1].In, cells[i+1].Pass); !slices.Equal(bottom, next) {
				t.Fatalf("rows %d→%d (%s→%s): bottom %v, next top %v", i, i+1,
					commits[i].Message, commits[i+1].Message, bottom, next)
			}
		} else if complete && len(bottom) > 0 {
			t.Fatalf("last row leaves lanes open at %v", bottom)
		}
	}
	has := func(segs []graphSeg, l int) bool {
		return slices.ContainsFunc(segs, func(s graphSeg) bool { return s.Lane == l })
	}
	for i, c := range cells {
		reached := map[plumbing.Hash]int{}
		for _, o := range c.Out {
			end := -1
			for x := i + 1; x < len(cells) && end < 0; x++ {
				switch {
				case has(cells[x].In, o.Lane):
					end = x
				case !has(cells[x].Pass, o.Lane):
					t.Fatalf("row %d: lane %d breaks off at row %d", i, o.Lane, x)
				}
			}
			if end < 0 {
				if complete {
					t.Fatalf("row %d: lane %d never ends", i, o.Lane)
				}
				continue
			}
			if !slices.Contains(commits[i].ParentHashes, commits[end].Hash) {
				t.Fatalf("row %d (%s): line in lane %d ends at %s, not a parent", i, commits[i].Message, o.Lane, commits[end].Message)
			}
			reached[commits[end].Hash]++
		}
		for _, p := range commits[i].ParentHashes {
			j, ok := pos[p]
			switch {
			case ok && j > i && reached[p] != 1:
				t.Fatalf("row %d (%s): parent %s reached %d times", i, commits[i].Message, commits[j].Message, reached[p])
			case ok && j < i && !c.Stub:
				t.Fatalf("row %d: parent above but no stub", i)
			}
		}
	}
}

func layout(t *testing.T, r *git.Repository, tips []plumbing.Hash, depth int) *graphLayout {
	t.Helper()
	l, err := layoutGraph(context.Background(), r.Storer, tips, depth)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestGraphMergeAndFork(t *testing.T) {
	// 0 ← 1 ← 3(merge 1,2)
	//   ↖ 2 ↙
	r, h := dag(t, [][]int{{}, {0}, {0}, {1, 2}})
	l := layout(t, r, []plumbing.Hash{h[3]}, 50)
	if !l.Complete || len(l.Cells) != 4 || l.Commits[0].Hash != h[3] || l.Commits[3].Hash != h[0] {
		t.Fatalf("layout: %+v", l)
	}
	want := []string{"0.0m o0.0 o1.1", "1.1 i1.1 o1.1 p0.0", "0.0 i0.0 o1.1 p1.1", "1.1 i1.1"}
	for i, c := range l.Cells {
		if got := c.encode(); got != want[i] {
			t.Errorf("row %d = %q, want %q", i, got, want[i])
		}
	}
	checkGraph(t, l.Commits, l.Cells, true)
}

func TestGraphCellEncoding(t *testing.T) {
	c := graphCell{Lane: 1, Color: 2, Merge: true, Stub: true,
		In: []graphSeg{{1, 2}}, Out: []graphSeg{{1, 2}, {12, 5}}, Pass: []graphSeg{{0, 0}}}
	s := c.encode()
	if s != "1.2ms i1.2 o1.2 o12.5 p0.0" {
		t.Fatalf("encode = %q", s)
	}
	back, err := parseCell(s)
	if err != nil || fmt.Sprint(back) != fmt.Sprint(c) {
		t.Fatalf("round trip: %+v, %v", back, err)
	}
	for _, bad := range []string{"", "x", "1", "1.8", "-1.0", "1.0 q1.0", "1.0 i", "1.0 i1", "99999.0", "1.0 o1.0.1"} {
		if _, err := parseCell(bad); err == nil {
			t.Errorf("parseCell(%q) accepted", bad)
		}
	}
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
				if p := rng.IntN(i); !slices.Contains(parents[i], p) {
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
		l := layout(t, r, tips, 1000)
		if len(l.Cells) != n || !l.Complete {
			t.Fatalf("trial %d: %d rows for %d commits", trial, len(l.Cells), n)
		}
		checkGraph(t, l.Commits, l.Cells, true)
		// Children always come before their parents, even with equal
		// timestamps.
		pos := map[plumbing.Hash]int{}
		for i, c := range l.Commits {
			pos[c.Hash] = i
		}
		for i, ps := range parents {
			for _, p := range ps {
				if pos[h[i]] > pos[h[p]] {
					t.Fatalf("trial %d: c%d listed after its parent c%d", trial, i, p)
				}
			}
		}

		// Paging gives the same rows as one long page.
		p2, more, _ := graphPageDirect(context.Background(), r.Storer, tips, 20, 20)
		if !more || len(p2) != 20 {
			t.Fatalf("page 2: %d rows, more=%v", len(p2), more)
		}
		for i := range p2 {
			if p2[i].Commit.Hash != l.Commits[20+i].Hash || p2[i].G != l.Cells[20+i].encode() {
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
// checks the graph's invariants, that children come before parents, and
// that pages are exactly the rows of one long layout.
func TestGraphSyntheticHistories(t *testing.T) {
	for depth := 2; depth <= 6; depth++ {
		t.Run(fmt.Sprintf("depth%d", depth), func(t *testing.T) {
			dag := gittest.Build(t, memory.NewStorage(), gittest.Options{Seed: uint64(depth) * 104729, MainLen: 60 / depth, MaxDepth: depth, BranchPct: 35, SameTime: depth%2 == 0})
			all := layout(t, dag.Repo, dag.Tips, 100_000)
			if !all.Complete || len(all.Cells) < 100 {
				t.Fatalf("%d commits, complete=%v", len(all.Cells), all.Complete)
			}
			t.Logf("%d commits", len(all.Cells))
			checkGraph(t, all.Commits, all.Cells, true)
			pos := map[plumbing.Hash]int{}
			for i, c := range all.Commits {
				pos[c.Hash] = i
			}
			for _, c := range all.Commits {
				for _, p := range c.ParentHashes {
					if pos[p] <= pos[c.Hash] {
						t.Fatalf("parent %s listed before child %s", p, c.Hash)
					}
				}
			}
			for skip := 0; skip < len(all.Cells); skip += commitsPerPage {
				page, more, err := graphPageDirect(context.Background(), dag.Repo.Storer, dag.Tips, skip, commitsPerPage)
				if err != nil {
					t.Fatal(err)
				}
				if wantMore := skip+commitsPerPage < len(all.Cells); more != wantMore {
					t.Fatalf("page at %d: more=%v", skip, more)
				}
				for i := range page {
					if page[i].Commit.Hash != all.Commits[skip+i].Hash || page[i].G != all.Cells[skip+i].encode() {
						t.Fatalf("page at %d, row %d differs from the long layout", skip, i)
					}
				}
			}
		})
	}
}
