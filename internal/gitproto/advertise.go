// Package gitproto speaks git's v0/v1 pack protocol (upload-pack and
// receive-pack) over any reader/writer pair, using go-git's pktline, packfile,
// revlist and sideband code (DESIGN.md §7).
//
// go-git ships a transport/server package, but it doesn't fit: its
// upload-pack never reads the client's "have" lines (so every fetch resends
// the whole history, and real git clients can desync during negotiation), and
// its receive-pack updates refs without checking their old values. This
// package does the protocol loops itself and keeps the plumbing from go-git.
//
// Supported: ofs-delta, side-band / side-band-64k, no-progress, symref,
// report-status, delete-refs. Not supported (and so not advertised): protocol
// v2, shallow/deepen, filter, multi_ack, thin packs, atomic pushes.
package gitproto

import (
	"errors"
	"fmt"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// Agent is the agent= capability value Superfund advertises.
const Agent = "superfund"

// ErrProtocol is wrapped by errors caused by a client speaking the protocol
// wrong (as opposed to I/O or repository errors).
var ErrProtocol = errors.New("protocol error")

func protoErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, args...))
}

// IsVisibleRef reports whether a ref is advertised to clients and may be
// written by pushes: branches and tags only. Everything else, notably
// refs/superfund/* (mirror staging), stays private.
func IsVisibleRef(name plumbing.ReferenceName) bool {
	return name.IsBranch() || name.IsTag()
}

// advertisement builds the ref advertisement for st. With head set (upload-
// pack), HEAD is included and a symref capability names its target.
//
// tips is every object id a client may "want": each ref's value and, for
// annotated tags, the peeled object.
func advertisement(st storer.Storer, caps *capability.List, head bool) (*packp.AdvRefs, map[plumbing.Hash]bool, error) {
	ar := packp.NewAdvRefs()
	ar.Capabilities = caps
	tips := map[plumbing.Hash]bool{}

	iter, err := st.IterReferences()
	if err != nil {
		return nil, nil, err
	}
	err = iter.ForEach(func(r *plumbing.Reference) error {
		if r.Type() != plumbing.HashReference || !IsVisibleRef(r.Name()) {
			return nil
		}
		ar.References[r.Name().String()] = r.Hash()
		tips[r.Hash()] = true
		if r.Name().IsTag() {
			if peeled, ok := peel(st, r.Hash()); ok {
				ar.Peeled[r.Name().String()] = peeled
				tips[peeled] = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	if head {
		if target, h, ok := resolveHEAD(st); ok {
			ar.Head = &h
			if err := caps.Add(capability.SymRef, "HEAD:"+target.String()); err != nil {
				return nil, nil, err
			}
		}
	}
	return ar, tips, nil
}

// peel follows annotated tags to the object they finally point at. ok is
// false if h isn't a tag object (lightweight tags need no peeling).
func peel(st storer.EncodedObjectStorer, h plumbing.Hash) (plumbing.Hash, bool) {
	cur := h
	for range 16 { // tags of tags are legal; loops are not
		tag, err := object.GetTag(st, cur)
		if err != nil {
			break
		}
		cur = tag.Target
	}
	return cur, cur != h
}

// resolveHEAD returns HEAD's symbolic target and its hash, if the target
// exists. An unborn HEAD (empty repo) gives ok=false.
func resolveHEAD(st storer.ReferenceStorer) (plumbing.ReferenceName, plumbing.Hash, bool) {
	ref, err := st.Reference(plumbing.HEAD)
	if err != nil || ref.Type() != plumbing.SymbolicReference {
		return "", plumbing.ZeroHash, false
	}
	target, err := st.Reference(ref.Target())
	if err != nil || target.Type() != plumbing.HashReference {
		return "", plumbing.ZeroHash, false
	}
	return ref.Target(), target.Hash(), true
}

// parseCaps splits a client's capability string ("side-band-64k agent=x").
func parseCaps(s string) (*capability.List, error) {
	l := capability.NewList()
	s = strings.TrimSpace(s)
	if s == "" {
		return l, nil
	}
	if err := l.Decode([]byte(s)); err != nil {
		return nil, protoErr("bad capabilities %q: %v", s, err)
	}
	return l, nil
}

// parseHash parses a 40-hex object id strictly.
func parseHash(s string) (plumbing.Hash, error) {
	if len(s) != 40 {
		return plumbing.ZeroHash, protoErr("bad object id %q", s)
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return plumbing.ZeroHash, protoErr("bad object id %q", s)
		}
	}
	return plumbing.NewHash(s), nil
}
