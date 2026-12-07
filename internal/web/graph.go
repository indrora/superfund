package web

// The commit graph on the Commits page, like `git log --graph`: commits are
// laid out in lanes on the server and each row's slice of the graph is drawn
// as a small inline SVG. No JavaScript, and colors come from CSS classes so
// the CSP needs no inline styles.

import (
	"container/heap"
	"errors"
	"fmt"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/indrora/superfund/internal/sigs"
)

const (
	graphLaneW  = 14 // px between lanes
	graphRowH   = 34 // px; must match table.graph td height in style.css
	graphColors = 8  // .g0 … .g7 in style.css
	graphNodeR  = 4
)

// graphLine is one stroke in a row's SVG.
type graphLine struct {
	D     string // SVG path data
	Class string // color class
}

// graphRef is a ref label shown next to a commit.
type graphRef struct {
	Name string
	Kind string // "head", "branch" or "tag"
}

// graphRow is one commit with its slice of the graph.
type graphRow struct {
	Commit *object.Commit
	Width  int
	NodeX  int
	NodeY  int
	NodeR  int
	Class  string // node color class
	Merge  bool
	Lines  []graphLine
	Refs   []graphRef
	Sig    *sigs.Info
}

// lane is a column waiting for a commit. A zero want means the lane is free.
type lane struct {
	want  plumbing.Hash
	color int
}

// grapher assigns commits to lanes, one row at a time, in walk order.
type grapher struct {
	lanes     []lane
	nextColor int
	seen      map[plumbing.Hash]bool
}

func newGrapher() *grapher { return &grapher{seen: map[plumbing.Hash]bool{}} }

func laneX(i int) int { return i*graphLaneW + graphLaneW/2 }

// stroke is a path from (x1,y1) to (x2,y2): straight if vertical, otherwise
// a soft S-curve.
func stroke(x1, y1, x2, y2, color int) graphLine {
	cls := fmt.Sprintf("g%d", color%graphColors)
	if x1 == x2 {
		return graphLine{D: fmt.Sprintf("M%d %dV%d", x1, y1, y2), Class: cls}
	}
	ym := (y1 + y2) / 2
	return graphLine{D: fmt.Sprintf("M%d %dC%d %d,%d %d,%d %d", x1, y1, x1, ym, x2, ym, x2, y2), Class: cls}
}

// free returns the first free lane, adding one if all are taken.
func (g *grapher) free() int {
	for i, l := range g.lanes {
		if l.want.IsZero() {
			return i
		}
	}
	g.lanes = append(g.lanes, lane{})
	return len(g.lanes) - 1
}

func (g *grapher) find(h plumbing.Hash) int {
	for i, l := range g.lanes {
		if l.want == h {
			return i
		}
	}
	return -1
}

func (g *grapher) color() int {
	c := g.nextColor
	g.nextColor++
	return c
}

// row places c and returns its drawing. Lines are drawn slightly past the
// row's edges (-1 and H+1) so rows join without hairline gaps.
func (g *grapher) row(c *object.Commit) graphRow {
	const top, bottom = -1, graphRowH + 1
	mid := graphRowH / 2
	g.seen[c.Hash] = true

	before := append([]lane(nil), g.lanes...)
	col := g.find(c.Hash)
	if col < 0 {
		// Nothing below us expected this commit: a branch tip.
		col = g.free()
		g.lanes[col] = lane{want: c.Hash, color: g.color()}
	}
	color := g.lanes[col].color
	var lines []graphLine

	// From the top edge: lanes that end here curve into the node; the rest
	// pass straight through.
	for i, l := range before {
		switch {
		case l.want.IsZero():
		case l.want == c.Hash:
			lines = append(lines, stroke(laneX(i), top, laneX(col), mid, l.color))
			g.lanes[i] = lane{}
		default:
			lines = append(lines, stroke(laneX(i), top, laneX(i), bottom, l.color))
		}
	}
	g.lanes[col] = lane{}

	// To the bottom edge: one line per parent. A parent some lane already
	// waits for joins that lane right away, as git's graph does.
	for k, p := range c.ParentHashes {
		if g.seen[p] {
			// Clock skew put the parent above its child; there's nowhere
			// to draw to, so leave a stub rather than a lane that never ends.
			lines = append(lines, stroke(laneX(col), mid, laneX(col), mid+graphNodeR+3, color))
			continue
		}
		if j := g.find(p); j >= 0 {
			lines = append(lines, stroke(laneX(col), mid, laneX(j), bottom, g.lanes[j].color))
			continue
		}
		j, pc := col, color
		if k > 0 || !g.lanes[col].want.IsZero() {
			j, pc = g.free(), g.color()
		}
		g.lanes[j] = lane{want: p, color: pc}
		lines = append(lines, stroke(laneX(col), mid, laneX(j), bottom, pc))
	}
	for len(g.lanes) > 0 && g.lanes[len(g.lanes)-1].want.IsZero() {
		g.lanes = g.lanes[:len(g.lanes)-1]
	}

	w := max(len(before), len(g.lanes), col+1)
	r := graphRow{Commit: c, Width: w * graphLaneW, NodeX: laneX(col), NodeY: mid,
		NodeR: graphNodeR, Class: fmt.Sprintf("g%d", color%graphColors), Merge: len(c.ParentHashes) > 1, Lines: lines}
	if r.Merge {
		r.NodeR = graphNodeR - 1
	}
	return r
}

// --- walking several tips at once ---

// commitHeap orders commits newest first by committer time, like
// `git log --date-order` without the topological guarantee.
type commitHeap []*object.Commit

func (h commitHeap) Len() int { return len(h) }
func (h commitHeap) Less(i, j int) bool {
	ti, tj := h[i].Committer.When, h[j].Committer.When
	if ti.Equal(tj) {
		return h[i].Hash.String() < h[j].Hash.String()
	}
	return ti.After(tj)
}
func (h commitHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *commitHeap) Push(x any)   { *h = append(*h, x.(*object.Commit)) }
func (h *commitHeap) Pop() any {
	old := *h
	c := old[len(old)-1]
	*h = old[:len(old)-1]
	return c
}

var errStopWalk = errors.New("stop")

// walkCommits visits every commit reachable from tips once, newest first.
// fn returns errStopWalk to stop early.
func walkCommits(r *git.Repository, tips []plumbing.Hash, fn func(*object.Commit) error) error {
	seen := map[plumbing.Hash]bool{}
	h := &commitHeap{}
	push := func(hash plumbing.Hash) {
		if seen[hash] {
			return
		}
		seen[hash] = true
		c, err := r.CommitObject(hash)
		if err != nil {
			return // a missing parent (shallow history): nothing to show
		}
		heap.Push(h, c)
	}
	for _, t := range tips {
		push(t)
	}
	for h.Len() > 0 {
		c := heap.Pop(h).(*object.Commit)
		if err := fn(c); err != nil {
			if errors.Is(err, errStopWalk) {
				return nil
			}
			return err
		}
		for _, p := range c.ParentHashes {
			push(p)
		}
	}
	return nil
}

// graphMargin is how many commits past the page are collected before
// sorting, so a child with an older (or equal) timestamp than its parent
// still sorts above it.
const graphMargin = 500

// topoOrder sorts commits so every child comes before its parents (among
// the commits given), newest first where the DAG allows: git's
// --date-order. Committer time alone isn't enough: scripted commits share
// timestamps and clocks skew.
func topoOrder(commits []*object.Commit) []*object.Commit {
	in := make(map[plumbing.Hash]int, len(commits))
	byHash := make(map[plumbing.Hash]*object.Commit, len(commits))
	for _, c := range commits {
		byHash[c.Hash] = c
	}
	for _, c := range commits {
		for _, p := range c.ParentHashes {
			if _, ok := byHash[p]; ok {
				in[p]++
			}
		}
	}
	ready := &commitHeap{}
	for _, c := range commits {
		if in[c.Hash] == 0 {
			heap.Push(ready, c)
		}
	}
	out := make([]*object.Commit, 0, len(commits))
	for ready.Len() > 0 {
		c := heap.Pop(ready).(*object.Commit)
		out = append(out, c)
		for _, p := range c.ParentHashes {
			pc, ok := byHash[p]
			if !ok {
				continue
			}
			if in[p]--; in[p] == 0 {
				heap.Push(ready, pc)
			}
		}
	}
	return out
}

// graphPage lays out commits reachable from tips and returns the rows for
// one page. Lanes are computed from the very first commit, so lines carry
// across page boundaries.
func graphPage(r *git.Repository, tips []plumbing.Hash, skip, n int, labels map[string][]graphRef) (rows []graphRow, more bool, err error) {
	want := skip + n + graphMargin
	var window []*object.Commit
	exhausted := true
	err = walkCommits(r, tips, func(c *object.Commit) error {
		if len(window) >= want {
			exhausted = false
			return errStopWalk
		}
		window = append(window, c)
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	order := topoOrder(window)
	g := newGrapher()
	for i, c := range order {
		if i >= skip+n {
			more = true
			break
		}
		row := g.row(c)
		if i >= skip {
			row.Refs = labels[c.Hash.String()]
			rows = append(rows, row)
		}
	}
	if !exhausted && len(order) >= skip+n {
		more = true
	}
	return rows, more, nil
}

// refLabels maps commit hashes to the branches and tags pointing at them.
func refLabels(branches, tags []refInfo) map[string][]graphRef {
	out := map[string][]graphRef{}
	for _, b := range branches {
		kind := "branch"
		if b.Head {
			kind = "head"
		}
		out[b.Hash] = append(out[b.Hash], graphRef{Name: b.Name, Kind: kind})
	}
	for _, t := range tags {
		out[t.Hash] = append(out[t.Hash], graphRef{Name: t.Name, Kind: "tag"})
	}
	return out
}

// tipsOf returns the distinct commit hashes of refs.
func tipsOf(refs ...[]refInfo) []plumbing.Hash {
	var out []plumbing.Hash
	seen := map[string]bool{}
	for _, list := range refs {
		for _, r := range list {
			if !seen[r.Hash] && strings.TrimSpace(r.Hash) != "" {
				seen[r.Hash] = true
				out = append(out, plumbing.NewHash(r.Hash))
			}
		}
	}
	return out
}
