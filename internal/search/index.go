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
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/oklog/ulid/v2"
	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/gitutil"
	"github.com/indrora/superfund/internal/store"
)

// maxFileSize is the largest file whose content is indexed. Bigger files are
// still findable by name. (zoekt's own default.)
const maxFileSize = 2 << 20

// State is what was last indexed for a repo, stored at index/<name>/state.
type State struct {
	Refs map[string]string `json:"refs"` // zoekt branch name → commit
	// Head is the first ref indexed (the HEAD branch, if it exists).
	// set-head changes it without moving any ref, and results list it
	// first, so it is part of "nothing changed".
	Head      string    `json:"head,omitempty"`
	Docs      int       `json:"docs"`
	IndexedAt time.Time `json:"indexed_at"`
	Took      string    `json:"took,omitempty"`
	Error     string    `json:"error,omitempty"`
	Truncated int       `json:"truncated,omitempty"` // refs left out by the cap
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
	headTarget := gitutil.HeadTarget(r.Storer)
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
		c, err := gitutil.PeelToCommit(r.Storer, ref.Hash())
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

// docKey identifies a file version: the same blob at the same path in
// several refs becomes one zoekt document listing all of them.
type docKey struct {
	path string
	blob plumbing.Hash
}

// buildIndex is build; tests replace it to act in the middle of a build.
var buildIndex = build

// build indexes refs of the repo at dir into indexDir as repository name.
//
// Each build writes shards under a fresh name (see shardPrefix) and then
// deletes the previous ones, instead of letting zoekt rename the new shard
// over the old: on Windows the searcher keeps loaded shards memory-mapped,
// and a mapped file can be deleted but not replaced.
func build(ctx context.Context, indexDir, name string, r *git.Repository, refs []selectedRef) (int, error) {
	gen := strings.ToLower(ulid.Make().String()) // unique even when the clock is coarse
	desc := zoekt.Repository{Name: name, Source: name}
	for _, ref := range refs {
		desc.Branches = append(desc.Branches, zoekt.RepositoryBranch{Name: ref.Name, Version: ref.Commit.Hash.String()})
		if ref.Commit.Committer.When.After(desc.LatestCommitDate) {
			desc.LatestCommitDate = ref.Commit.Committer.When
		}
	}
	opts := index.Options{
		IndexDir:              indexDir,
		ShardPrefixOverride:   shardPrefix(name, gen),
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
		err = gitutil.WalkTree(ctx, tree, func(e gitutil.Entry) error {
			if !e.IsRegular() {
				return nil // dirs and symlinks
			}
			k := docKey{path: e.Path, blob: e.Hash}
			if _, ok := branches[k]; !ok {
				order = append(order, k)
				if sz, err := r.Storer.EncodedObjectSize(e.Hash); err == nil {
					sizes[k] = sz
				}
			}
			branches[k] = append(branches[k], ref.Name)
			return nil
		})
		if err != nil {
			return 0, fmt.Errorf("%s: %w", ref.Name, err)
		}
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
			content, err := gitutil.ReadBlob(blob, maxFileSize)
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
	if err := removeShards(indexDir, name, gen); err != nil {
		return len(order), fmt.Errorf("remove old shards: %w", err)
	}
	return len(order), nil
}

// shardPrefix names one build's shards "<repo>@<generation>". Repo names
// can't contain "@" (names.Validate), so one repo's shards can't be
// mistaken for another's. zoekt query-escapes it to "%40" on disk.
func shardPrefix(name, gen string) string { return name + "@" + gen }

// removeShards deletes a repo's shard files (and .meta sidecars), except
// those of generation keep ("" removes all). Files named the zoekt default
// way ("<repo>_v16...") are removed too.
func removeShards(indexDir, name, keep string) error {
	entries, err := os.ReadDir(indexDir)
	if err != nil {
		return err
	}
	ours := url.QueryEscape(name + "@")
	legacy := url.QueryEscape(name) + "_v"
	kept := ""
	if keep != "" {
		kept = url.QueryEscape(shardPrefix(name, keep)) + "_v"
	}
	var errs []error
	for _, e := range entries {
		f := e.Name()
		if e.IsDir() || !(strings.HasPrefix(f, ours) || strings.HasPrefix(f, legacy)) {
			continue
		}
		if kept != "" && strings.HasPrefix(f, kept) {
			continue
		}
		if err := removeFile(filepath.Join(indexDir, f)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeFile deletes path, retrying briefly: on Windows a shard can't be
// deleted while the searcher is opening it to load, which it does right
// after a build. A missing file is not an error.
func removeFile(path string) error {
	var err error
	for i := range 5 {
		if err = os.Remove(path); err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		time.Sleep(time.Duration(i+1) * 50 * time.Millisecond)
	}
	return err
}

// indexedRepos returns the names of repos with shards in indexDir (never
// nil). Only shards named by shardPrefix count: a legacy "<repo>_v16" name
// can't be told apart from a repo whose name contains "_v".
func indexedRepos(indexDir string) (map[string]bool, error) {
	names := map[string]bool{}
	entries, err := os.ReadDir(indexDir)
	if err != nil {
		return names, err
	}
	for _, e := range entries {
		esc, _, ok := strings.Cut(e.Name(), url.QueryEscape("@"))
		if e.IsDir() || !ok {
			continue
		}
		if name, err := url.QueryUnescape(esc); err == nil && name != "" {
			names[name] = true
		}
	}
	return names, nil
}

// dropShards deletes all of a repo's shards.
func dropShards(indexDir, name string) error { return removeShards(indexDir, name, "") }

// sameRefs reports whether a previous index covered exactly these refs.
func sameRefs(st State, refs []selectedRef) bool {
	if st.Error != "" || len(st.Refs) != len(refs) || st.Head != headOf(refs) {
		return false
	}
	for _, r := range refs {
		if st.Refs[r.Name] != r.Commit.Hash.String() {
			return false
		}
	}
	return true
}

// headOf is State.Head for refs.
func headOf(refs []selectedRef) string {
	if len(refs) == 0 {
		return ""
	}
	return refs[0].Name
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
