package gitutil

import (
	"context"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// PathWalker answers "did this path change between two commits?" cheaply,
// by comparing tree hashes one level at a time: two commits whose top-level
// "src" trees have the same hash agree on everything under src, so most
// comparisons stop after decoding one or two small trees instead of diffing
// whole commits. Lookups are memoized, so each tree is decoded once.
//
// A PathWalker is for one request; it is not safe for concurrent use.
type PathWalker struct {
	st    storer.EncodedObjectStorer
	comps []string // path components; empty for the root
	memo  map[memoKey]plumbing.Hash
}

type memoKey struct {
	tree  plumbing.Hash
	depth int
}

// NewPathWalker makes a walker for path p ("" is the whole tree).
func NewPathWalker(st storer.EncodedObjectStorer, p string) *PathWalker {
	w := &PathWalker{st: st, memo: map[memoKey]plumbing.Hash{}}
	if p = strings.Trim(p, "/"); p != "" {
		w.comps = strings.Split(p, "/")
	}
	return w
}

// child is the hash of component depth inside tree h, or zero if it isn't
// there (or a parent along the way isn't a directory).
func (w *PathWalker) child(h plumbing.Hash, depth int) plumbing.Hash {
	if h.IsZero() {
		return h
	}
	k := memoKey{h, depth}
	if v, ok := w.memo[k]; ok {
		return v
	}
	var out plumbing.Hash
	if t, err := object.GetTree(w.st, h); err == nil {
		name := w.comps[depth]
		last := depth == len(w.comps)-1
		for _, e := range t.Entries {
			if e.Name == name {
				if last || e.Mode == filemode.Dir {
					out = e.Hash
				}
				break
			}
		}
	}
	w.memo[k] = out
	return out
}

// Hash is the object at the path in c (zero if c has nothing there).
func (w *PathWalker) Hash(c *object.Commit) plumbing.Hash {
	h := c.TreeHash
	for i := range w.comps {
		h = w.child(h, i)
	}
	return h
}

// Same reports whether a and b have identical content at the path
// (including both lacking it).
func (w *PathWalker) Same(a, b *object.Commit) bool {
	ha, hb := a.TreeHash, b.TreeHash
	for i := range w.comps {
		if ha == hb {
			return true
		}
		ha, hb = w.child(ha, i), w.child(hb, i)
	}
	return ha == hb
}

// PathLog calls fn, newest first, for each commit reachable from from that
// changes path p, with git's default history simplification (what
// `git log -- p` shows): a commit is listed if its content at p differs from
// every parent's; when it matches some parent, only the first such parent is
// followed, so merges that brought nothing new to p prune whole side
// branches. fn may return ErrStop.
//
// At most maxScan commits are examined. scanned is how many were; complete
// is false if the walk was cut short by maxScan or by ctx (whose error is
// then returned), so the caller can say the history may go further back.
func PathLog(ctx context.Context, st storer.EncodedObjectStorer, from plumbing.Hash, p string, maxScan int,
	fn func(*object.Commit) error) (scanned int, complete bool, err error) {
	w := NewPathWalker(st, p)
	follow := map[plumbing.Hash][]plumbing.Hash{}
	limited := false
	err = WalkCommits(ctx, st, []plumbing.Hash{from},
		func(c *object.Commit) []plumbing.Hash {
			next := follow[c.Hash]
			delete(follow, c.Hash)
			return next
		},
		func(c *object.Commit) error {
			if scanned >= maxScan {
				limited = true
				return ErrStop
			}
			scanned++
			show, next := w.simplify(c)
			follow[c.Hash] = next
			if show {
				return fn(c)
			}
			return nil
		})
	switch {
	case err != nil:
		return scanned, false, err
	case limited:
		return scanned, false, nil
	}
	return scanned, true, nil
}

// simplify decides whether c changes the path and which parents to follow.
func (w *PathWalker) simplify(c *object.Commit) (show bool, follow []plumbing.Hash) {
	if len(c.ParentHashes) == 0 {
		return !w.Hash(c).IsZero(), nil
	}
	for _, ph := range c.ParentHashes {
		pc, err := object.GetCommit(w.st, ph)
		if err != nil {
			continue // a missing parent can't be TREESAME
		}
		if w.Same(c, pc) {
			return false, []plumbing.Hash{ph}
		}
	}
	return true, c.ParentHashes
}
