package gitutil

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"

	"github.com/indrora/superfund/internal/names"
)

// ErrIncomplete is wrapped when a push names or links to objects that
// neither it nor the repository has.
var ErrIncomplete = errors.New("missing necessary objects")

// CheckIncoming vets the objects of a push (in incoming, a quarantine
// store) before they join the repository (base), like git's
// receive.fsckObjects plus its connectivity check:
//
//   - every tip the push wants a ref to point at exists;
//   - every object links only to objects in incoming or base (a commit's
//     tree and parents, a tree's entries except submodules, a tag's target);
//   - every tree entry name passes names.CheckTreePath, so trees with
//     ".git" in any spelling, "..", or a backslash never get in.
//
// base is trusted to be complete: everything the server stores passed this
// check, so an object found there needs no walk of its own. That is why a
// push that fails must add nothing to base, not even its pack.
func CheckIncoming(ctx context.Context, base, incoming storer.EncodedObjectStorer, tips []plumbing.Hash) error {
	known := map[plumbing.Hash]bool{}
	has := func(h plumbing.Hash) bool {
		if ok, seen := known[h]; seen {
			return ok
		}
		ok := incoming.HasEncodedObject(h) == nil || base.HasEncodedObject(h) == nil
		known[h] = ok
		return ok
	}
	need := func(h plumbing.Hash, what string, of plumbing.Hash) error {
		if !has(h) {
			return fmt.Errorf("%w: %s %s of %s", ErrIncomplete, what, h, of)
		}
		return nil
	}
	for _, t := range tips {
		if !has(t) {
			return fmt.Errorf("%w: %s", ErrIncomplete, t)
		}
	}

	iter, err := incoming.IterEncodedObjects(plumbing.AnyObject)
	if err != nil {
		return err
	}
	defer iter.Close()
	return iter.ForEach(func(obj plumbing.EncodedObject) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		h := obj.Hash()
		switch obj.Type() {
		case plumbing.CommitObject:
			c, err := object.DecodeCommit(incoming, obj)
			if err != nil {
				return fmt.Errorf("commit %s: %w", h, err)
			}
			if err := need(c.TreeHash, "tree", h); err != nil {
				return err
			}
			for _, p := range c.ParentHashes {
				if err := need(p, "parent", h); err != nil {
					return err
				}
			}
		case plumbing.TreeObject:
			t, err := object.DecodeTree(incoming, obj)
			if err != nil {
				return fmt.Errorf("tree %s: %w", h, err)
			}
			for _, e := range t.Entries {
				if err := names.CheckTreePath(e.Name); err != nil {
					return fmt.Errorf("tree %s: %w", h, err)
				}
				if e.Mode == filemode.Submodule {
					continue // a commit in another repository
				}
				if err := need(e.Hash, "entry "+e.Name, h); err != nil {
					return err
				}
			}
		case plumbing.TagObject:
			t, err := object.DecodeTag(incoming, obj)
			if err != nil {
				return fmt.Errorf("tag %s: %w", h, err)
			}
			if err := need(t.Target, "target", h); err != nil {
				return err
			}
		}
		return nil
	})
}
