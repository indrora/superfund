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

// ErrWrongType is wrapped when a push links to an object of the wrong type:
// a commit's tree that isn't a tree, a directory entry that is a blob, a tag
// whose target isn't the type it declares.
var ErrWrongType = errors.New("object links to the wrong type of object")

// entryType is the object type a tree entry of mode m must point at.
// Submodule entries are skipped by the caller; any other mode (regular,
// executable, symlink, git's old group-writable files) names a blob.
func entryType(m filemode.FileMode) plumbing.ObjectType {
	if m == filemode.Dir {
		return plumbing.TreeObject
	}
	return plumbing.BlobObject
}

// CheckIncoming vets the objects of a push (in incoming, a quarantine
// store) before they join the repository (base), like git's
// receive.fsckObjects plus its connectivity check:
//
//   - every tip the push wants a ref to point at exists;
//   - every object links only to objects in incoming or base (a commit's
//     tree and parents, a tree's entries except submodules, a tag's target),
//     and each of those is of the type the link calls for (ErrWrongType);
//   - every tree entry name passes names.CheckTreePath, so trees with
//     ".git" in any spelling, "..", or a backslash never get in.
//
// base is trusted to be complete: everything the server stores passed this
// check, so an object found there needs no walk of its own. That is why a
// push that fails must add nothing to base, not even its pack.
func CheckIncoming(ctx context.Context, base, incoming storer.EncodedObjectStorer, tips []plumbing.Hash) error {
	// known caches each linked object's type; InvalidObject means it is
	// in neither store.
	known := map[plumbing.Hash]plumbing.ObjectType{}
	typeOf := func(h plumbing.Hash) plumbing.ObjectType {
		if t, seen := known[h]; seen {
			return t
		}
		t := plumbing.InvalidObject
		if obj, err := incoming.EncodedObject(plumbing.AnyObject, h); err == nil && obj != nil {
			t = obj.Type()
		} else if obj, err := base.EncodedObject(plumbing.AnyObject, h); err == nil && obj != nil {
			t = obj.Type()
		}
		known[h] = t
		return t
	}
	// need checks that h exists and, unless want is AnyObject, that it is a
	// want: git fsck refuses a commit whose tree is a blob, a directory
	// entry that names a blob, or a tag that lies about its target's type,
	// and readers of such objects fail in confusing ways.
	need := func(h plumbing.Hash, want plumbing.ObjectType, what string, of plumbing.Hash) error {
		got := typeOf(h)
		switch {
		case got == plumbing.InvalidObject:
			return fmt.Errorf("%w: %s %s of %s", ErrIncomplete, what, h, of)
		case want != plumbing.AnyObject && got != want:
			return fmt.Errorf("%w: %s %s of %s is a %s, not a %s", ErrWrongType, what, h, of, got, want)
		}
		return nil
	}
	for _, t := range tips {
		if typeOf(t) == plumbing.InvalidObject {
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
			if err := need(c.TreeHash, plumbing.TreeObject, "tree", h); err != nil {
				return err
			}
			for _, p := range c.ParentHashes {
				if err := need(p, plumbing.CommitObject, "parent", h); err != nil {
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
				if err := need(e.Hash, entryType(e.Mode), "entry "+e.Name, h); err != nil {
					return err
				}
			}
		case plumbing.TagObject:
			t, err := object.DecodeTag(incoming, obj)
			if err != nil {
				return fmt.Errorf("tag %s: %w", h, err)
			}
			if err := need(t.Target, t.TargetType, "target", h); err != nil {
				return err
			}
		}
		return nil
	})
}
