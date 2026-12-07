package web

// The commit graph on the Commits page, like `git log --graph`. The server
// assigns commits to lanes and describes each row as a graphCell: the node's
// lane and the segments crossing the row. Cells travel to the browser in a
// compact text encoding (encode/parseCell) and the <sf-graph> component in
// static/app.js draws them from shared SVG fragments.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"

	"github.com/indrora/superfund/internal/gitutil"
	"github.com/indrora/superfund/internal/sigs"
)

const (
	graphLaneW  = 14   // px between lanes; style.css and the fragments in commits.html
	graphRowH   = 34   // px; must match table.graph td height in style.css
	graphColors = 8    // .g0 … .g7 in style.css
	graphLanes  = 4096 // most lanes a stored cell may name; more means it's corrupt
)

// graphSeg is a line in one lane of a row, with its color (0…7).
type graphSeg struct{ Lane, Color int }

// graphCell is one row of the graph. In segments run from the top edge (at
// their lane) into the node, Out from the node to the bottom edge, Pass
// straight from top to bottom. A row's bottom lanes (Out and Pass) are
// exactly the next row's top lanes (In and Pass).
type graphCell struct {
	Lane, Color   int
	Merge         bool
	Stub          bool // a parent sorted above its child (clock skew): a short stub, no lane
	In, Out, Pass []graphSeg
}

// graphRow is a commit as the Commits page shows it.
type graphRow struct {
	Commit *object.Commit
	G      string // encoded graphCell, for <sf-graph data-g>
	Refs   []graphRef
	Sig    *sigs.Info
}

// graphRef is a ref label shown next to a commit.
type graphRef struct {
	Name  string
	Kind  string // "head", "branch" or "tag"
	Query string // value for ?h= (refInfo.Query)
}

// encode writes c in the format app.js parses: the node as "lane.color",
// with "m" for a merge and "s" for a stub, then "iL.C", "oL.C" and "pL.C"
// for each In, Out and Pass segment. For example "1.2m i1.2 o1.2 o2.5 p0.0"
// is a merge in lane 1 that continues down lane 1 and forks to lane 2, with
// lane 0 passing by.
func (c graphCell) encode() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d.%d", c.Lane, c.Color)
	if c.Merge {
		b.WriteByte('m')
	}
	if c.Stub {
		b.WriteByte('s')
	}
	for _, part := range []struct {
		tag  string
		segs []graphSeg
	}{{"i", c.In}, {"o", c.Out}, {"p", c.Pass}} {
		for _, s := range part.segs {
			fmt.Fprintf(&b, " %s%d.%d", part.tag, s.Lane, s.Color)
		}
	}
	return b.String()
}

// parseCell reverses encode. It is strict: stored cells that don't parse
// mean a corrupt cache entry.
func parseCell(s string) (graphCell, error) {
	var c graphCell
	toks := strings.Fields(s)
	if len(toks) == 0 {
		return c, errors.New("graph: empty cell")
	}
	node := toks[0]
	node, c.Stub = strings.CutSuffix(node, "s")
	node, c.Merge = strings.CutSuffix(node, "m")
	var err error
	if c.Lane, c.Color, err = parseLaneColor(node); err != nil {
		return c, err
	}
	for _, t := range toks[1:] {
		if t == "" {
			continue
		}
		lane, color, err := parseLaneColor(t[1:])
		if err != nil {
			return c, err
		}
		seg := graphSeg{lane, color}
		switch t[0] {
		case 'i':
			c.In = append(c.In, seg)
		case 'o':
			c.Out = append(c.Out, seg)
		case 'p':
			c.Pass = append(c.Pass, seg)
		default:
			return c, fmt.Errorf("graph: bad segment %q", t)
		}
	}
	return c, nil
}

func parseLaneColor(s string) (lane, color int, err error) {
	l, col, ok := strings.Cut(s, ".")
	lane, err1 := strconv.Atoi(l)
	color, err2 := strconv.Atoi(col)
	if !ok || err1 != nil || err2 != nil || lane < 0 || lane >= graphLanes || color < 0 || color >= graphColors {
		return 0, 0, fmt.Errorf("graph: bad lane %q", s)
	}
	return lane, color, nil
}

// lane is a column waiting for a commit. A zero want means the lane is free.
type lane struct {
	want  plumbing.Hash
	color int
	// hidden lanes are reserved for a line into older rows (an extension,
	// graphindex.go) and aren't drawn until a commit draws a line to them.
	hidden bool
}

// grapher assigns commits to lanes, one row at a time, in date order.
type grapher struct {
	lanes     []lane
	nextColor int
	seen      map[plumbing.Hash]bool
}

func newGrapher() *grapher { return &grapher{seen: map[plumbing.Hash]bool{}} }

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

func seg(lane, color int) graphSeg { return graphSeg{lane, color % graphColors} }

// row places c and describes its row.
func (g *grapher) row(c *object.Commit) graphCell {
	g.seen[c.Hash] = true

	before := append([]lane(nil), g.lanes...)
	col := g.find(c.Hash)
	if col < 0 {
		// Nothing above expected this commit: a branch tip.
		col = g.free()
		g.lanes[col] = lane{want: c.Hash, color: g.color()}
	}
	color := g.lanes[col].color
	cell := graphCell{Lane: col, Color: color % graphColors, Merge: len(c.ParentHashes) > 1}

	// From the top edge: lanes that end here run into the node; the rest
	// pass straight through.
	for i, l := range before {
		switch {
		case l.want.IsZero() || l.hidden:
		case l.want == c.Hash:
			cell.In = append(cell.In, seg(i, l.color))
			g.lanes[i] = lane{}
		default:
			cell.Pass = append(cell.Pass, seg(i, l.color))
		}
	}
	g.lanes[col] = lane{}

	// To the bottom edge: one line per parent. A parent some lane already
	// waits for joins that lane right away, as git's graph does.
	for k, p := range c.ParentHashes {
		if g.seen[p] {
			// Clock skew put the parent above its child; there's nowhere
			// to draw to, so leave a stub rather than a lane that never ends.
			cell.Stub = true
			continue
		}
		if j := g.find(p); j >= 0 {
			g.lanes[j].hidden = false
			cell.Out = append(cell.Out, seg(j, g.lanes[j].color))
			continue
		}
		j, pc := col, color
		if k > 0 || !g.lanes[col].want.IsZero() {
			j, pc = g.free(), g.color()
		}
		g.lanes[j] = lane{want: p, color: pc}
		cell.Out = append(cell.Out, seg(j, pc))
	}
	for len(g.lanes) > 0 && g.lanes[len(g.lanes)-1].want.IsZero() {
		g.lanes = g.lanes[:len(g.lanes)-1]
	}
	return cell
}

// graphMargin is how many commits past the last laid-out row are collected
// before sorting, so a child with an older (or equal) timestamp than its
// parent still sorts above it.
const graphMargin = 500

// graphLayout is the top of a history, laid out.
type graphLayout struct {
	Commits   []*object.Commit // date order, newest first
	Cells     []graphCell
	Complete  bool // the whole history: nothing below the last row
	NextColor int  // where an extension's colors continue
}

// layoutGraph lays out the first depth commits reachable from tips. Lanes
// start at the first commit, so a page is only right as part of the whole
// layout above it.
func layoutGraph(ctx context.Context, st storer.EncodedObjectStorer, tips []plumbing.Hash, depth int) (*graphLayout, error) {
	want := depth + graphMargin
	var window []*object.Commit
	exhausted := true
	err := gitutil.WalkCommits(ctx, st, tips, nil, func(c *object.Commit) error {
		if len(window) >= want {
			exhausted = false
			return gitutil.ErrStop
		}
		window = append(window, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	order := gitutil.DateOrder(window)
	out := &graphLayout{Complete: exhausted && len(order) <= depth}
	order = order[:min(depth, len(order))]
	g := newGrapher()
	for _, c := range order {
		out.Cells = append(out.Cells, g.row(c))
	}
	out.Commits, out.NextColor = order, g.nextColor
	return out, nil
}

// graphPageDirect lays out just enough history for one page, without the
// cache: the fallback when there's no store or the index isn't ready in time.
func graphPageDirect(ctx context.Context, st storer.EncodedObjectStorer, tips []plumbing.Hash, skip, n int) (rows []graphRow, more bool, err error) {
	l, err := layoutGraph(ctx, st, tips, skip+n)
	if err != nil {
		return nil, false, err
	}
	for i := skip; i < len(l.Cells); i++ {
		rows = append(rows, graphRow{Commit: l.Commits[i], G: l.Cells[i].encode()})
	}
	return rows, !l.Complete, nil
}

// refLabels maps commit hashes to the branches and tags pointing at them.
func refLabels(branches, tags []refInfo) map[string][]graphRef {
	out := map[string][]graphRef{}
	for _, b := range branches {
		kind := "branch"
		if b.Head {
			kind = "head"
		}
		out[b.Hash] = append(out[b.Hash], graphRef{Name: b.Name, Kind: kind, Query: b.Query})
	}
	for _, t := range tags {
		out[t.Hash] = append(out[t.Hash], graphRef{Name: t.Name, Kind: "tag", Query: t.Query})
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
