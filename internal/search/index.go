// Package search is Superfund's full-text code search (DESIGN.md §10), built
// on zoekt's index format and searcher.
//
// Indexing does not use zoekt's gitindex package: that shells out to the git
// binary, and Superfund doesn't depend on one at runtime. Instead the
// selected refs' trees are read with go-git and fed to zoekt's index.Builder
// directly, which also keeps ref selection (§10.3) in our hands.
package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/store"
)

// maxFileSize is the largest file whose content is indexed. Bigger files are
// still findable by name. (zoekt's own default.)
const maxFileSize = 2 << 20

// State is what was last indexed for a repo, stored at index/<name>/state.
type State struct {
	Refs      map[string]string `json:"refs"` // zoekt branch name → commit
	Docs      int               `json:"docs"`
	IndexedAt time.Time         `json:"indexed_at"`
	Took      string            `json:"took,omitempty"`
	Error     string            `json:"error,omitempty"`
	Truncated int               `json:"truncated,omitempty"` // refs left out by the cap
}

// selectedRef is a ref chosen for indexing.
type selectedRef struct {
	Name   string // as zoekt and the UI see it: "main", "v1.0"
	Commit *object.Commit
}

// mirrorRefPattern matches the refs mirror sync creates to preserve history
// (§11.2): "<b>-rewritten-<ts>", "<b>-deleted-<ts>", "<t>-moved-<ts>" and
// timestamp refs "<b>-<ts>[-<sha7>]". They are never indexed (§10.3), but
// only in mirrors: elsewhere a branch may legitimately be called that.
var mirrorRefPattern = regexp.MustCompile(`-(rewritten-|deleted-|moved-|local-)?\d{4}-\d{2}-\d{2}-\d{2}-\d{2}(-[0-9a-f]{7})?$`)

// selectRefs picks at most max refs: the HEAD branch, other branches newest
// first, then tags newest first (§10.3). Internal refs (refs/superfund/...)
// are never considered.
func selectRefs(r *git.Repository, max int, mirror bool) (refs []selectedRef, dropped int, err error) {
	if max <= 0 || max > config.ZoektMaxRefs {
		max = config.ZoektMaxRefs
	}
	var headTarget plumbing.ReferenceName
	if h, err := r.Storer.Reference(plumbing.HEAD); err == nil && h.Type() == plumbing.SymbolicReference {
		headTarget = h.Target()
	}
	type cand struct {
		name string
		tag  bool
		head bool
		when time.Time
		cmt  *object.Commit
	}
	var cands []cand
	iter, err := r.References()
	if err != nil {
		return nil, 0, err
	}
	err = iter.ForEach(func(ref *plumbing.Reference) error {
		n := ref.Name()
		if ref.Type() != plumbing.HashReference || (!n.IsBranch() && !n.IsTag()) {
			return nil
		}
		if mirror && mirrorRefPattern.MatchString(n.Short()) {
			return nil
		}
		c, err := peel(r, ref.Hash())
		if err != nil {
			return nil // tag of a non-commit
		}
		when := c.Committer.When
		if n.IsTag() {
			if t, err := r.TagObject(ref.Hash()); err == nil {
				when = t.Tagger.When
			}
		}
		cands = append(cands, cand{name: n.Short(), tag: n.IsTag(), head: n == headTarget, when: when, cmt: c})
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.head != b.head {
			return a.head
		}
		if a.tag != b.tag {
			return !a.tag
		}
		if !a.when.Equal(b.when) {
			return a.when.After(b.when)
		}
		return a.name < b.name
	})
	seen := map[string]bool{}
	for _, c := range cands {
		if seen[c.name] {
			continue // a tag named like a branch: the branch wins
		}
		if len(refs) == max {
			dropped++
			continue
		}
		seen[c.name] = true
		refs = append(refs, selectedRef{Name: c.name, Commit: c.cmt})
	}
	return refs, dropped, nil
}

func peel(r *git.Repository, h plumbing.Hash) (*object.Commit, error) {
	for range 8 {
		obj, err := r.Object(plumbing.AnyObject, h)
		if err != nil {
			return nil, err
		}
		switch o := obj.(type) {
		case *object.Commit:
			return o, nil
		case *object.Tag:
			h = o.Target
		default:
			return nil, errors.New("not a commit")
		}
	}
	return nil, errors.New("tag chain too long")
}

// docKey identifies a file version: the same blob at the same path in
// several refs becomes one zoekt document listing all of them.
type docKey struct {
	path string
	blob plumbing.Hash
}

// build indexes refs of the repo at dir into indexDir as repository name.
func build(ctx context.Context, indexDir, name string, r *git.Repository, refs []selectedRef) (int, error) {
	desc := zoekt.Repository{Name: name, Source: name}
	for _, ref := range refs {
		desc.Branches = append(desc.Branches, zoekt.RepositoryBranch{Name: ref.Name, Version: ref.Commit.Hash.String()})
		if ref.Commit.Committer.When.After(desc.LatestCommitDate) {
			desc.LatestCommitDate = ref.Commit.Committer.When
		}
	}
	opts := index.Options{
		IndexDir:              indexDir,
		RepositoryDescription: desc,
		DisableCTags:          true, // no universal-ctags dependency (§10.1)
		SizeMax:               maxFileSize,
		Parallelism:           1,
	}
	opts.SetDefaults()

	// Collect documents across refs in order, so the HEAD branch's files
	// are added first.
	var order []docKey
	branches := map[docKey][]string{}
	sizes := map[docKey]int64{}
	for _, ref := range refs {
		tree, err := ref.Commit.Tree()
		if err != nil {
			return 0, err
		}
		w := object.NewTreeWalker(tree, true, nil)
		for {
			if err := ctx.Err(); err != nil {
				w.Close()
				return 0, err
			}
			p, e, err := w.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				w.Close()
				return 0, err
			}
			if e.Mode != filemode.Regular && e.Mode != filemode.Executable && e.Mode != filemode.Deprecated {
				continue // dirs, symlinks, submodules
			}
			k := docKey{path: p, blob: e.Hash}
			if _, ok := branches[k]; !ok {
				order = append(order, k)
				if sz, err := r.Storer.EncodedObjectSize(e.Hash); err == nil {
					sizes[k] = sz
				}
			}
			branches[k] = append(branches[k], ref.Name)
		}
		w.Close()
	}

	b, err := index.NewBuilder(opts)
	if err != nil {
		return 0, err
	}
	for _, k := range order {
		if err := ctx.Err(); err != nil {
			b.Abort()
			return 0, err
		}
		doc := index.Document{Name: k.path, Branches: branches[k]}
		if sizes[k] > maxFileSize {
			doc.SkipReason = index.SkipReasonTooLarge // still findable by name
		} else {
			blob, err := r.BlobObject(k.blob)
			if err != nil {
				b.Abort()
				return 0, fmt.Errorf("%s: %w", k.path, err)
			}
			content, err := readBlob(blob)
			if err != nil {
				b.Abort()
				return 0, fmt.Errorf("%s: %w", k.path, err)
			}
			doc.Content = content
		}
		if err := b.Add(doc); err != nil {
			b.Abort()
			return 0, err
		}
	}
	if err := b.Finish(); err != nil {
		return 0, err
	}
	return len(order), nil
}

func readBlob(b *object.Blob) ([]byte, error) {
	rd, err := b.Reader()
	if err != nil {
		return nil, err
	}
	defer rd.Close()
	return io.ReadAll(io.LimitReader(rd, maxFileSize+1))
}

// dropShards deletes a repo's shards (and their .meta sidecar files).
func dropShards(indexDir, name string) error {
	opts := index.Options{IndexDir: indexDir, RepositoryDescription: zoekt.Repository{Name: name}}
	var errs []error
	for _, s := range opts.FindAllShards() {
		for _, p := range []string{s, s + ".meta"} {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// sameRefs reports whether a previous index covered exactly these refs.
func sameRefs(st State, refs []selectedRef) bool {
	if st.Error != "" || len(st.Refs) != len(refs) {
		return false
	}
	for _, r := range refs {
		if st.Refs[r.Name] != r.Commit.Hash.String() {
			return false
		}
	}
	return true
}

func loadState(s *store.Store, name string) (State, bool) {
	var st State
	if s == nil {
		return st, false
	}
	err := s.Get(store.KeyIndexState(name), &st)
	return st, err == nil
}

// shortList is for log lines.
func shortList(refs []selectedRef) string {
	names := make([]string, 0, len(refs))
	for _, r := range refs {
		names = append(names, r.Name)
	}
	if len(names) > 5 {
		return strings.Join(names[:5], ",") + fmt.Sprintf(",…(+%d)", len(names)-5)
	}
	return strings.Join(names, ",")
}
