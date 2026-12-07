// Package gitutil holds the git object plumbing every part of Superfund
// shares: following tags, finding the default branch, walking trees and
// history, and reading blobs with a size cap. Pushes, fetches, the web UI,
// search, archives, hooks and mirrors all go through these, so a given
// repository looks the same to each of them (one answer to "what is HEAD",
// one rule for which tree paths are acceptable, one tag-depth limit).
package gitutil

import (
	"errors"
	"fmt"
	"io"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// MaxTagDepth bounds chains of tags pointing at tags. They are legal; loops
// are not, and a hostile repository could otherwise make us spin.
const MaxTagDepth = 16

// ShortHashLen is how many hex digits of an object id are shown to people.
const ShortHashLen = 10

// ShortHash abbreviates a hex object id for display, so the web UI and event
// summaries show a commit the same way. Shorter input is returned as is.
// Not for names that are stored or published (archive directory names,
// preserved mirror refs): those keep their own documented lengths.
func ShortHash(h string) string {
	return h[:min(len(h), ShortHashLen)]
}

var (
	// ErrTagChain is returned for a chain of tags longer than MaxTagDepth.
	ErrTagChain = errors.New("tag chain too long")
	// ErrNotCommit is returned when a peeled object isn't a commit.
	ErrNotCommit = errors.New("not a commit")
	// ErrTooLarge is returned when a blob is bigger than the caller's cap.
	ErrTooLarge = errors.New("blob too large")
)

// Peel follows annotated tags from h to the object they finally name. A
// hash that isn't a tag is returned as is (decoded).
func Peel(st storer.EncodedObjectStorer, h plumbing.Hash) (object.Object, error) {
	if st == nil {
		return nil, errors.New("gitutil: nil storer")
	}
	for range MaxTagDepth {
		obj, err := object.GetObject(st, h)
		if err != nil {
			return nil, err
		}
		tag, ok := obj.(*object.Tag)
		if !ok {
			return obj, nil
		}
		h = tag.Target
	}
	return nil, ErrTagChain
}

// PeelHash is Peel for callers that only need the final object's hash, such
// as the "^{}" lines of a ref advertisement. Only tag objects are decoded.
func PeelHash(st storer.EncodedObjectStorer, h plumbing.Hash) (plumbing.Hash, error) {
	if st == nil {
		return plumbing.ZeroHash, errors.New("gitutil: nil storer")
	}
	for range MaxTagDepth {
		obj, err := st.EncodedObject(plumbing.AnyObject, h)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		if obj.Type() != plumbing.TagObject {
			return h, nil
		}
		tag, err := object.DecodeTag(st, obj)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		h = tag.Target
	}
	return plumbing.ZeroHash, ErrTagChain
}

// PeelToCommit follows tags from h to a commit.
func PeelToCommit(st storer.EncodedObjectStorer, h plumbing.Hash) (*object.Commit, error) {
	obj, err := Peel(st, h)
	if err != nil {
		return nil, err
	}
	c, ok := obj.(*object.Commit)
	if !ok {
		return nil, fmt.Errorf("%w: %s is a %s", ErrNotCommit, obj.ID(), obj.Type())
	}
	return c, nil
}

// PeelToTree follows tags from h to a tree: a commit's, or a tree itself.
// A tag of a blob gives (nil, nil): there is no tree to speak of.
func PeelToTree(st storer.EncodedObjectStorer, h plumbing.Hash) (*object.Tree, error) {
	obj, err := Peel(st, h)
	if err != nil {
		return nil, err
	}
	switch o := obj.(type) {
	case *object.Commit:
		return o.Tree()
	case *object.Tree:
		return o, nil
	}
	return nil, nil
}

// HeadTarget is the branch HEAD points at, whether or not it exists yet. It
// is "" if HEAD is missing or detached (bare server repos never are).
func HeadTarget(st storer.ReferenceStorer) plumbing.ReferenceName {
	if st == nil {
		return ""
	}
	ref, err := st.Reference(plumbing.HEAD)
	if err != nil || ref.Type() != plumbing.SymbolicReference {
		return ""
	}
	return ref.Target()
}

// ResolveHEAD returns the default branch and the hash it points at. ok is
// false for an unborn HEAD (an empty repository).
func ResolveHEAD(st storer.ReferenceStorer) (name plumbing.ReferenceName, hash plumbing.Hash, ok bool) {
	t := HeadTarget(st)
	if t == "" {
		return "", plumbing.ZeroHash, false
	}
	ref, err := st.Reference(t)
	if err != nil || ref.Type() != plumbing.HashReference {
		return "", plumbing.ZeroHash, false
	}
	return t, ref.Hash(), true
}

// ReadBlob reads all of b, or fails with ErrTooLarge if it is bigger than
// limit bytes.
func ReadBlob(b *object.Blob, limit int64) ([]byte, error) {
	if b == nil {
		return nil, errors.New("gitutil: nil blob")
	}
	if b.Size > limit {
		return nil, fmt.Errorf("%w: %d bytes (limit %d)", ErrTooLarge, b.Size, limit)
	}
	rd, err := b.Reader()
	if err != nil {
		return nil, err
	}
	defer rd.Close()
	// The size comes from the object header; never trust it to bound the
	// read on its own.
	data, err := io.ReadAll(io.LimitReader(rd, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, limit)
	}
	return data, nil
}

// CopyBlob streams b into w.
func CopyBlob(w io.Writer, b *object.Blob) error {
	if b == nil {
		return errors.New("gitutil: nil blob")
	}
	rd, err := b.Reader()
	if err != nil {
		return err
	}
	defer rd.Close()
	_, err = io.Copy(w, rd)
	return err
}
