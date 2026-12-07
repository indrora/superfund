package gitutil

import (
	"container/heap"
	"context"
	"errors"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// ErrStop, returned by a walk callback, ends the walk without an error.
var ErrStop = errors.New("stop walking")

// commitHeap orders commits newest first by committer time, like
// `git log --date-order` without the topological guarantee. Equal times are
// broken by hash so the order never depends on map iteration.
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

// WalkCommits visits every commit reachable from tips once, newest first by
// committer time. fn returns ErrStop to end early. parents, if not nil,
// chooses which parents of a visited commit to follow (all of them
// otherwise); history simplification uses it. Missing parents (a shallow
// or damaged repository) are skipped. The walk ends with ctx.Err() when ctx
// is done.
func WalkCommits(ctx context.Context, st storer.EncodedObjectStorer, tips []plumbing.Hash,
	parents func(*object.Commit) []plumbing.Hash, fn func(*object.Commit) error) error {
	seen := map[plumbing.Hash]bool{}
	h := &commitHeap{}
	push := func(hash plumbing.Hash) {
		if seen[hash] {
			return
		}
		seen[hash] = true
		c, err := object.GetCommit(st, hash)
		if err != nil {
			return // a missing parent: nothing to show
		}
		heap.Push(h, c)
	}
	for _, t := range tips {
		push(t)
	}
	for h.Len() > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := heap.Pop(h).(*object.Commit)
		if err := fn(c); err != nil {
			if errors.Is(err, ErrStop) {
				return nil
			}
			return err
		}
		next := c.ParentHashes
		if parents != nil {
			next = parents(c)
		}
		for _, p := range next {
			push(p)
		}
	}
	return nil
}

// DateOrder sorts commits so every child comes before its parents (among
// the commits given), newest first where the DAG allows: git's
// --date-order. Committer time alone isn't enough, since scripted commits
// share timestamps and clocks skew.
func DateOrder(commits []*object.Commit) []*object.Commit {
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
