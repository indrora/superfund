package archive

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/revlist"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// BundleRef is one ref recorded in a bundle.
type BundleRef struct {
	Name plumbing.ReferenceName
	Hash plumbing.Hash
}

// BundleRefs lists what a bundle of the repo should contain: every branch
// and tag (only ref, if it's non-empty), plus HEAD when it resolves and is
// included, so `git clone x.bundle` checks out the default branch.
//
// Superfund's internal refs (refs/superfund/...) are never included.
func BundleRefs(st storer.Storer, only plumbing.ReferenceName) ([]BundleRef, error) {
	if st == nil {
		return nil, errors.New("archive: nil storer")
	}
	var out []BundleRef
	iter, err := st.IterReferences()
	if err != nil {
		return nil, err
	}
	err = iter.ForEach(func(r *plumbing.Reference) error {
		n := r.Name()
		if r.Type() != plumbing.HashReference || (!n.IsBranch() && !n.IsTag()) {
			return nil
		}
		if only != "" && n != only {
			return nil
		}
		out = append(out, BundleRef{Name: n, Hash: r.Hash()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if head, err := st.Reference(plumbing.HEAD); err == nil && head.Type() == plumbing.SymbolicReference {
		for _, r := range out {
			if r.Name == head.Target() {
				out = append([]BundleRef{{Name: plumbing.HEAD, Hash: r.Hash}}, out...)
				break
			}
		}
	}
	return out, nil
}

// BundleKey identifies a bundle's content: a hash of its ref lines. Two
// requests with the same refs at the same tips get the same bundle.
func BundleKey(refs []BundleRef) string {
	h := sha256.New()
	for _, r := range refs {
		fmt.Fprintf(h, "%s %s\n", r.Hash, r.Name)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// WriteBundle writes a v2 git bundle with no prerequisites: the header, one
// line per ref, a blank line, then a pack of everything reachable from the
// refs. go-git has no bundle writer, so this is the format by hand (see
// git's Documentation/gitformat-bundle.txt).
func WriteBundle(ctx context.Context, w io.Writer, st storer.Storer, refs []BundleRef) error {
	if len(refs) == 0 {
		return errors.New("archive: nothing to bundle")
	}
	bw := bufio.NewWriter(w)
	if _, err := io.WriteString(bw, "# v2 git bundle\n"); err != nil {
		return err
	}
	tips := make([]plumbing.Hash, 0, len(refs))
	seen := map[plumbing.Hash]bool{}
	for _, r := range refs {
		if strings.ContainsAny(string(r.Name), "\n ") {
			return fmt.Errorf("archive: bad ref name %q", r.Name)
		}
		if _, err := fmt.Fprintf(bw, "%s %s\n", r.Hash, r.Name); err != nil {
			return err
		}
		if !seen[r.Hash] {
			seen[r.Hash] = true
			tips = append(tips, r.Hash)
		}
	}
	if _, err := io.WriteString(bw, "\n"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// revlist follows annotated tags to their targets, so tag objects and
	// everything under them are included.
	objs, err := revlist.Objects(st, tips, nil)
	if err != nil {
		return fmt.Errorf("archive: walk objects: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := packfile.NewEncoder(bw, st, false).Encode(objs, 10); err != nil {
		return fmt.Errorf("archive: encode pack: %w", err)
	}
	return bw.Flush()
}
