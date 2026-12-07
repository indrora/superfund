package gitproto

import (
	"context"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// AncestorLimit bounds how many commits IsAncestor will visit before giving
// up. Huge histories then report "unknown" instead of stalling a push.
const AncestorLimit = 200_000

// IsAncestor reports whether old is reachable from new (so moving a ref from
// old to new is a fast-forward). known is false if the walk hit
// AncestorLimit, ctx ended, or an object was missing.
func IsAncestor(ctx context.Context, st storer.EncodedObjectStorer, old, new plumbing.Hash) (isAncestor, known bool) {
	if old == new {
		return true, true
	}
	seen := map[plumbing.Hash]bool{new: true}
	queue := []plumbing.Hash{new}
	for len(queue) > 0 {
		if len(seen) > AncestorLimit || ctx.Err() != nil {
			return false, false
		}
		h := queue[0]
		queue = queue[1:]
		c, err := object.GetCommit(st, h)
		if err != nil {
			return false, false
		}
		for _, p := range c.ParentHashes {
			if p == old {
				return true, true
			}
			if !seen[p] {
				seen[p] = true
				queue = append(queue, p)
			}
		}
	}
	return false, true
}
