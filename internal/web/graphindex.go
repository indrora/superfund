package web

// The commit graph index: each view's layout (graph.go) is computed once,
// stored in Badger and extended in place when pushes add commits on top, so
// a page is a few chunk reads instead of a walk of the history.
//
// A view is "all" (every branch and tag), "ref:<full ref>" or
// "commit:<sha>". Its meta entry records the tips it was laid out from;
// rows live in chunks of graphChunkRows, numbered up from the oldest row so
// that new rows on top only touch the last chunk or two. When the tips move:
//
//   - every old tip still a tip, or a direct parent of a new commit: extend
//     (extendGraph). New commits go above all old rows, in date order among
//     themselves, so a merged branch whose commits are older than the top
//     row is listed above it, as `git log --topo-order` would, rather than
//     interleaved by date as a fresh build would. Lines and parentage stay
//     exact; only that ordering differs until the next rebuild.
//   - anything else (force push, deleted ref): rebuild.
//
// Pushes trigger this eagerly (Listen); a page that finds its view stale does
// the same, so missed events and restarts only cost the first view.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"

	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/gitutil"
	"github.com/indrora/superfund/internal/store"
)

const (
	graphViewAll   = "all"
	graphChunkRows = 1000
	// graphDepth is how many rows a build lays out: as deep as paging goes.
	graphDepth = maxCommitsSkip + commitsPerPage
	// graphExtendMax bounds the commits one extension adds; a bigger push
	// rebuilds instead.
	graphExtendMax = 5000
	// graphWait is how long a page waits for its view's index before laying
	// out its own rows; the index keeps building in the background.
	graphWait         = 3 * time.Second
	graphBuildTimeout = 5 * time.Minute
)

// graphTTL is how long a view's entries live after they were last written:
// views nobody views or pushes to age out. A variable for tests.
var graphTTL = 7 * 24 * time.Hour

// graphMeta describes one cached view.
type graphMeta struct {
	View      string    `json:"view"`
	Tips      []string  `json:"tips"` // sorted
	Gen       string    `json:"gen"`  // chunk generation; new for every full build
	Rows      int       `json:"rows"`
	Complete  bool      `json:"complete"` // rows hold the whole history
	NextColor int       `json:"next_color"`
	Bottom    time.Time `json:"bottom"` // committer time of the last row
}

// graphChunk holds rows k*graphChunkRows … by sequence number (0 = oldest):
// commit hashes and encoded cells.
type graphChunk struct {
	H []string `json:"h"`
	G []string `json:"g"`
}

// graphIndex runs index builds: one at a time per view, shared by everyone
// who asks meanwhile.
type graphIndex struct {
	mu      sync.Mutex
	ctx     context.Context // parent of background work; set by Listen
	running map[string]chan struct{}
	closed  bool // Listen has ended: start nothing new
	wg      sync.WaitGroup

	builds, extends atomic.Int64 // for tests
}

var errGraphStale = errors.New("graph index missing or out of date")

// errGraphRebuild ends an extension that can't keep the layout right.
var errGraphRebuild = errors.New("graph index needs a rebuild")

// graphView names the view of one ref's history (or one commit's).
func graphView(rv *rev) string {
	if rv.Ref != "" {
		return "ref:" + rv.Ref.String()
	}
	return "commit:" + rv.Commit.Hash.String()
}

// graphViewID turns a view into a key segment: ref names contain "/".
func graphViewID(view string) string {
	sum := sha256.Sum256([]byte(view))
	return hex.EncodeToString(sum[:12])
}

// viewTips resolves a view's tips now.
func viewTips(r *git.Repository, view string) ([]plumbing.Hash, error) {
	switch {
	case view == graphViewAll:
		branches, tags, err := listRefs(r)
		return tipsOf(branches, tags), err
	case strings.HasPrefix(view, "ref:"):
		ref, err := r.Reference(plumbing.ReferenceName(strings.TrimPrefix(view, "ref:")), true)
		if err != nil {
			return nil, err
		}
		c, err := gitutil.PeelToCommit(r.Storer, ref.Hash())
		if err != nil {
			return nil, err
		}
		return []plumbing.Hash{c.Hash}, nil
	case strings.HasPrefix(view, "commit:"):
		return []plumbing.Hash{plumbing.NewHash(strings.TrimPrefix(view, "commit:"))}, nil
	}
	return nil, fmt.Errorf("graph: unknown view %q", view)
}

func tipStrings(tips []plumbing.Hash) []string {
	out := make([]string, len(tips))
	for i, t := range tips {
		out[i] = t.String()
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// graphPage returns one page of a view's graph: from the index when it is
// current (or can be brought up to date within graphWait), otherwise laid
// out directly for this request.
func (s *Server) graphPage(ctx context.Context, r *git.Repository, repoName, view string, tips []plumbing.Hash, skip, n int) ([]graphRow, bool, error) {
	if s.opts.Store != nil {
		rows, more, err := s.readGraph(r, repoName, view, tips, skip, n)
		if errors.Is(err, errGraphStale) {
			t := time.NewTimer(graphWait)
			select {
			case <-s.graphs.refresh(s, repoName, view):
			case <-t.C:
			case <-ctx.Done():
			}
			t.Stop()
			if err := ctx.Err(); err != nil {
				return nil, false, err // the build carries on for the next request
			}
			rows, more, err = s.readGraph(r, repoName, view, tips, skip, n)
		}
		if err == nil {
			return rows, more, nil
		}
		if !errors.Is(err, errGraphStale) {
			s.log.Warn("commit graph index unreadable; dropped it", "repo", repoName, "view", view, "err", err)
		}
	}
	return graphPageDirect(ctx, r.Storer, tips, skip, n)
}

// graphRows reads a stored view's rows by position (0 = top), loading
// chunks as needed.
type graphRows struct {
	get      func(key []byte, v any) error
	repo, id string
	m        *graphMeta
	chunks   map[int]*graphChunk
}

func (g *graphRows) chunk(k int) (*graphChunk, error) {
	if ch := g.chunks[k]; ch != nil {
		return ch, nil
	}
	ch := &graphChunk{}
	if err := g.get(store.KeyGraphChunk(g.repo, g.id, g.m.Gen, k), ch); err != nil {
		return nil, fmt.Errorf("graph chunk %d: %w", k, err)
	}
	if want := min(graphChunkRows, g.m.Rows-k*graphChunkRows); len(ch.H) != want || len(ch.G) != want {
		return nil, fmt.Errorf("graph chunk %d: %d/%d rows, want %d", k, len(ch.H), len(ch.G), want)
	}
	if g.chunks == nil {
		g.chunks = map[int]*graphChunk{}
	}
	g.chunks[k] = ch
	return ch, nil
}

func (g *graphRows) at(i int) (hash, cell string, err error) {
	seq := g.m.Rows - 1 - i
	if i < 0 || seq < 0 {
		return "", "", fmt.Errorf("graph row %d out of range", i)
	}
	ch, err := g.chunk(seq / graphChunkRows)
	if err != nil {
		return "", "", err
	}
	return ch.H[seq%graphChunkRows], ch.G[seq%graphChunkRows], nil
}

// readGraph serves a page from the index. errGraphStale means there's no
// index for these tips; any other error means the entry was unreadable, and
// it has been dropped so the next request rebuilds it.
func (s *Server) readGraph(r *git.Repository, repoName, view string, tips []plumbing.Hash, skip, n int) (rows []graphRow, more bool, err error) {
	id := graphViewID(view)
	err = s.opts.Store.View(func(txn *store.Txn) error {
		var m graphMeta
		if err := txn.Get(store.KeyGraphMeta(repoName, id), &m); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errGraphStale
			}
			return err
		}
		if m.View != view || !slices.Equal(m.Tips, tipStrings(tips)) {
			return errGraphStale
		}
		more = skip+n < m.Rows || !m.Complete
		rd := graphRows{get: txn.Get, repo: repoName, id: id, m: &m}
		for i := skip; i < min(skip+n, m.Rows); i++ {
			h, g, err := rd.at(i)
			if err != nil {
				return err
			}
			if _, err := parseCell(g); err != nil {
				return err
			}
			if !isHex(h) || len(h) != 40 {
				return fmt.Errorf("graph row %d: bad hash %q", i, h)
			}
			rows = append(rows, graphRow{Commit: &object.Commit{Hash: plumbing.NewHash(h)}, G: g})
		}
		return nil
	})
	for i := 0; err == nil && i < len(rows); i++ {
		var c *object.Commit
		if c, err = r.CommitObject(rows[i].Commit.Hash); err == nil {
			rows[i].Commit = c
		}
	}
	if err != nil && !errors.Is(err, errGraphStale) {
		_ = s.opts.Store.Delete(store.KeyGraphMeta(repoName, id))
	}
	return rows, more, err
}

// refresh brings a view's index up to date in the background, unless that
// is already under way, and returns a channel closed when it is done.
func (x *graphIndex) refresh(s *Server, repoName, view string) <-chan struct{} {
	key := repoName + "\x00" + view
	x.mu.Lock()
	defer x.mu.Unlock()
	if ch, ok := x.running[key]; ok {
		return ch
	}
	if x.closed {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	if x.running == nil {
		x.running = map[string]chan struct{}{}
	}
	ch := make(chan struct{})
	x.running[key] = ch
	parent := x.ctx
	if parent == nil {
		parent = context.Background()
	}
	x.wg.Add(1)
	go func() {
		ctx, cancel := context.WithTimeout(parent, graphBuildTimeout)
		defer func() {
			cancel()
			if p := recover(); p != nil {
				s.log.Error("panic in commit graph index", "repo", repoName, "view", view, "panic", p)
			}
			x.mu.Lock()
			delete(x.running, key)
			x.mu.Unlock()
			close(ch)
			x.wg.Done()
		}()
		if err := s.refreshGraph(ctx, repoName, view); err != nil {
			s.log.Warn("commit graph index not updated", "repo", repoName, "view", view, "err", err)
		}
	}()
	return ch
}

// refreshGraph extends or rebuilds a view's index for its current tips.
func (s *Server) refreshGraph(ctx context.Context, repoName, view string) error {
	r, closeRepo, err := s.opts.Repos.OpenRead(repoName)
	if err != nil {
		return err
	}
	defer func() { _ = closeRepo() }()
	id := graphViewID(view)
	tips, err := viewTips(r, view)
	if err != nil {
		_ = s.opts.Store.Delete(store.KeyGraphMeta(repoName, id)) // the ref is gone
		return err
	}
	var old *graphMeta
	if m := new(graphMeta); s.opts.Store.Get(store.KeyGraphMeta(repoName, id), m) == nil && m.View == view {
		old = m
	}
	if old != nil {
		if slices.Equal(old.Tips, tipStrings(tips)) {
			return nil
		}
		err := s.extendGraph(ctx, r.Storer, repoName, id, *old, tips)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		if errors.Is(err, errGraphRebuild) {
			s.log.Debug("commit graph index: rebuilding", "repo", repoName, "view", view, "why", err)
		} else {
			s.log.Warn("commit graph index: extension failed; rebuilding", "repo", repoName, "view", view, "err", err)
		}
	}
	return s.buildGraph(ctx, r.Storer, repoName, view, tips, old)
}

// buildGraph lays out a view from scratch and stores it under a new
// generation, then drops the old generation's chunks.
func (s *Server) buildGraph(ctx context.Context, st storer.EncodedObjectStorer, repoName, view string, tips []plumbing.Hash, old *graphMeta) error {
	s.graphs.builds.Add(1)
	l, err := layoutGraph(ctx, st, tips, graphDepth)
	if err != nil {
		return err
	}
	id := graphViewID(view)
	m := graphMeta{View: view, Tips: tipStrings(tips), Gen: strconv.FormatInt(time.Now().UnixNano(), 36),
		Rows: len(l.Cells), Complete: l.Complete, NextColor: l.NextColor}
	if old != nil && old.Gen == m.Gen {
		m.Gen += "x" // two builds in one clock tick
	}
	if len(l.Commits) > 0 {
		m.Bottom = commitTime(l.Commits[len(l.Commits)-1])
	}
	for k := 0; k*graphChunkRows < m.Rows; k++ {
		var ch graphChunk
		for seq := k * graphChunkRows; seq < min((k+1)*graphChunkRows, m.Rows); seq++ {
			i := m.Rows - 1 - seq
			ch.H = append(ch.H, l.Commits[i].Hash.String())
			ch.G = append(ch.G, l.Cells[i].encode())
		}
		if err := s.opts.Store.Put(store.KeyGraphChunk(repoName, id, m.Gen, k), ch, graphTTL); err != nil {
			return err
		}
	}
	if err := s.opts.Store.Put(store.KeyGraphMeta(repoName, id), m, graphTTL); err != nil {
		return err
	}
	if old != nil {
		_ = s.opts.Store.Update(func(txn *store.Txn) error {
			for k := 0; k*graphChunkRows < old.Rows; k++ {
				if err := txn.Delete(store.KeyGraphChunk(repoName, id, old.Gen, k)); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return nil
}

// graphJoin is a line from the new rows into an old row: down lane Lane
// through the old rows above Row, then into Row's node.
type graphJoin struct {
	Lane, Row, Color int
	Want             plumbing.Hash
}

// extendGraph adds the commits new since m (reachable from tips) as rows
// above the old ones. The old rows are only touched where a new line runs
// down into them, so the chunks rewritten are the top one or two plus those
// a line reaches. It returns errGraphRebuild when extending would get the
// graph wrong.
func (s *Server) extendGraph(ctx context.Context, st storer.EncodedObjectStorer, repoName, id string, m graphMeta, tips []plumbing.Hash) error {
	rows := &graphRows{get: s.opts.Store.Get, repo: repoName, id: id, m: &m}

	// find locates an old commit's row, reading rows from the top down only
	// as far as needed: new commits nearly always sit on the newest ones.
	pos, scanned := map[plumbing.Hash]int{}, 0
	find := func(h plumbing.Hash) (int, error) {
		for {
			if i, ok := pos[h]; ok {
				return i, nil
			}
			if scanned >= m.Rows {
				return -1, nil
			}
			hs, _, err := rows.at(scanned)
			if err != nil {
				return -1, err
			}
			pos[plumbing.NewHash(hs)] = scanned
			scanned++
		}
	}

	// Walk the new commits, stopping at old ones. hit records old commits
	// that new tips or new commits point at directly.
	oldTips, newTips := map[string]bool{}, map[string]bool{}
	for _, t := range m.Tips {
		oldTips[t] = true
	}
	hit := map[plumbing.Hash]bool{}
	var fresh []plumbing.Hash
	for _, t := range tips {
		newTips[t.String()] = true
		if oldTips[t.String()] {
			continue
		}
		i, err := find(t)
		if err != nil {
			return err
		}
		if i >= 0 {
			hit[t] = true
		} else {
			fresh = append(fresh, t)
		}
	}
	var added []*object.Commit
	var findErr error
	err := gitutil.WalkCommits(ctx, st, fresh, func(c *object.Commit) []plumbing.Hash {
		var next []plumbing.Hash
		for _, p := range c.ParentHashes {
			i, err := find(p)
			switch {
			case err != nil:
				findErr = err
			case i >= 0:
				hit[p] = true
			default:
				next = append(next, p)
			}
		}
		return next
	}, func(c *object.Commit) error {
		if findErr != nil {
			return findErr
		}
		// The index stops short of the root, and the walk has gone below
		// its last row: these are old commits the index left out, not new
		// ones, and belong under it.
		if !m.Complete && commitTime(c).Before(m.Bottom) {
			return fmt.Errorf("%w: %s is below the index", errGraphRebuild, c.Hash)
		}
		if len(added) >= graphExtendMax {
			return fmt.Errorf("%w: more than %d new commits", errGraphRebuild, graphExtendMax)
		}
		added = append(added, c)
		return nil
	})
	if err == nil {
		err = findErr
	}
	if err != nil {
		return err
	}
	// Every old tip must still be in the history: still a tip, or reached
	// from a new commit. (A tip reached only through other old commits would
	// do too, but proving that costs a walk; rebuild instead.)
	for _, t := range m.Tips {
		if !newTips[t] && !hit[plumbing.NewHash(t)] {
			return fmt.Errorf("%w: old tip %.12s left the history", errGraphRebuild, t)
		}
	}

	// Decoded old rows, patched in place.
	patched := map[int]*graphCell{}
	cell := func(i int) (*graphCell, error) {
		if c := patched[i]; c != nil {
			return c, nil
		}
		_, g, err := rows.at(i)
		if err != nil {
			return nil, err
		}
		c, err := parseCell(g)
		if err != nil {
			return nil, err
		}
		patched[i] = &c
		return &c, nil
	}
	// fits reports whether a line can run down lane l into row r: nothing
	// else uses l in the rows above r, nor at r's top edge.
	fits := func(l, r int) (bool, error) {
		for i := 0; i <= r; i++ {
			c, err := cell(i)
			if err != nil {
				return false, err
			}
			segs := slices.Concat(c.In, c.Pass)
			if i < r {
				segs = append(slices.Concat(segs, c.Out), graphSeg{Lane: c.Lane})
			}
			if slices.ContainsFunc(segs, func(sg graphSeg) bool { return sg.Lane == l }) {
				return false, nil
			}
		}
		return true, nil
	}

	order := gitutil.DateOrder(added)
	cells, joins, next, err := layoutAbove(order, m.NextColor, nil)
	if err != nil {
		return err
	}
	allFit := true
	for i := range joins {
		if joins[i].Row, err = find(joins[i].Want); err != nil {
			return err
		}
		if joins[i].Row < 0 {
			return fmt.Errorf("%w: parent %s not in the index", errGraphRebuild, joins[i].Want) // a parent missing from the repository
		}
		ok, err := fits(joins[i].Lane, joins[i].Row)
		if err != nil {
			return err
		}
		allFit = allFit && ok
	}
	if !allFit {
		// Some line would land on a lane the old rows use. Pick a free lane
		// for each (preferring the target's own), reserve them, and lay the
		// new rows out again so their lines end up in those lanes.
		taken := map[int]bool{}
		for i, j := range joins {
			target, err := cell(j.Row)
			if err != nil {
				return err
			}
			lane := -1
			for l := -1; l < graphLanes && lane < 0; l++ {
				cand := l
				if l < 0 {
					cand = target.Lane
				}
				if taken[cand] {
					continue
				}
				ok, err := fits(cand, j.Row)
				if err != nil {
					return err
				}
				if ok {
					lane = cand
				}
			}
			if lane < 0 {
				return fmt.Errorf("%w: no free lane", errGraphRebuild)
			}
			taken[lane], joins[i].Lane = true, lane
		}
		want := joins
		if cells, joins, next, err = layoutAbove(order, m.NextColor, want); err != nil {
			return err
		}
		for i := range joins {
			j := slices.IndexFunc(want, func(w graphJoin) bool { return w.Want == joins[i].Want })
			if j < 0 || want[j].Lane != joins[i].Lane {
				return fmt.Errorf("%w: reserved lanes moved", errGraphRebuild) // can't happen: every reserved lane is used as reserved
			}
			joins[i].Row = want[j].Row
		}
	}
	for _, j := range joins {
		for i := 0; i <= j.Row; i++ {
			c, err := cell(i)
			if err != nil {
				return err
			}
			if i < j.Row {
				c.Pass = append(c.Pass, seg(j.Lane, j.Color))
			} else {
				c.In = append(c.In, seg(j.Lane, j.Color))
			}
		}
	}

	// Write the touched chunks and the new meta together.
	k := len(order)
	writes := map[int]*graphChunk{}
	set := func(seq int, h, g string) error {
		n := seq / graphChunkRows
		ch := writes[n]
		if ch == nil {
			ch = &graphChunk{}
			if n*graphChunkRows < m.Rows {
				old, err := rows.chunk(n)
				if err != nil {
					return err
				}
				ch.H, ch.G = slices.Clone(old.H), slices.Clone(old.G)
			}
			writes[n] = ch
		}
		o := seq % graphChunkRows
		for len(ch.H) <= o {
			ch.H, ch.G = append(ch.H, ""), append(ch.G, "")
		}
		ch.H[o], ch.G[o] = h, g
		return nil
	}
	for i, c := range patched {
		h, _, err := rows.at(i)
		if err != nil {
			return err
		}
		if err := set(m.Rows-1-i, h, c.encode()); err != nil {
			return err
		}
	}
	for j := k - 1; j >= 0; j-- {
		if err := set(m.Rows+k-1-j, order[j].Hash.String(), cells[j].encode()); err != nil {
			return err
		}
	}
	m.Rows += k
	m.Tips, m.NextColor = tipStrings(tips), next
	s.graphs.extends.Add(1)
	return s.opts.Store.Update(func(txn *store.Txn) error {
		for n, ch := range writes {
			if err := txn.Put(store.KeyGraphChunk(repoName, id, m.Gen, n), ch, graphTTL); err != nil {
				return err
			}
		}
		return txn.Put(store.KeyGraphMeta(repoName, id), m, graphTTL)
	})
}

// layoutAbove lays out new commits as if they were the whole history, then
// reports the lanes left open at the bottom: lines into old rows. reserve
// fixes the lanes of some of those lines in advance; they are kept free for
// them, and drawn from where the first child reaches them.
func layoutAbove(order []*object.Commit, nextColor int, reserve []graphJoin) ([]graphCell, []graphJoin, int, error) {
	g := newGrapher()
	g.nextColor = nextColor
	for _, j := range slices.SortedFunc(slices.Values(reserve), func(a, b graphJoin) int { return a.Lane - b.Lane }) {
		for len(g.lanes) <= j.Lane {
			g.lanes = append(g.lanes, lane{})
		}
		g.lanes[j.Lane] = lane{want: j.Want, color: g.color(), hidden: true}
	}
	cells := make([]graphCell, len(order))
	for i, c := range order {
		cells[i] = g.row(c)
	}
	var open []graphJoin
	for i, l := range g.lanes {
		if l.hidden {
			return nil, nil, 0, fmt.Errorf("%w: unused reserved lane", errGraphRebuild) // reserved for a parent no new commit has
		}
		if !l.want.IsZero() {
			open = append(open, graphJoin{Lane: i, Color: l.color, Want: l.want})
		}
	}
	return cells, open, g.nextColor, nil
}

// Listen keeps cached commit graphs current with pushes until ctx ends. It
// is an optimisation: a page that finds its view stale updates it too.
// The server's other background work (lastchange.go) also runs under ctx
// and is waited for here.
func (s *Server) Listen(ctx context.Context, sub *events.Subscription) {
	s.graphs.mu.Lock()
	s.graphs.ctx = ctx
	s.graphs.mu.Unlock()
	s.lastJobs.mu.Lock()
	s.lastJobs.ctx = ctx
	s.lastJobs.mu.Unlock()
	defer func() {
		// Let running builds and walks stop (their context is ctx) before
		// the store closes under them.
		s.graphs.mu.Lock()
		s.graphs.closed = true
		s.graphs.mu.Unlock()
		s.lastJobs.mu.Lock()
		s.lastJobs.closed = true
		s.lastJobs.mu.Unlock()
		s.graphs.wg.Wait()
		s.lastJobs.wg.Wait()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-sub.C:
			if !ok {
				return
			}
			switch ev.Type {
			case events.TypePush, events.TypeMirrorSync, events.TypeRepoRestore:
				s.updateGraphs(ev.Repo)
			}
		case <-sub.Missed:
			// Views of the missed repos are caught up when next viewed.
			sub.TakeMissed()
		}
	}
}

// updateGraphs refreshes every cached view of a repo except single-commit
// ones, which never change.
func (s *Server) updateGraphs(repoName string) {
	if s.opts.Store == nil || repoName == "" {
		return
	}
	var views []string
	_ = s.opts.Store.Scan(store.PrefixGraphMeta(repoName), store.ScanOptions{}, func(_, val []byte) error {
		var m graphMeta
		if json.Unmarshal(val, &m) == nil && m.View != "" && !strings.HasPrefix(m.View, "commit:") {
			views = append(views, m.View)
		}
		return nil
	})
	for _, v := range views {
		s.graphs.refresh(s, repoName, v)
	}
}

// commitTime is the date-order key.
func commitTime(c *object.Commit) time.Time { return c.Committer.When }
