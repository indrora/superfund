package web

import (
	"context"
	"errors"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/indrora/superfund/internal/gitutil"
	"github.com/indrora/superfund/internal/store"
)

// Read-side limits. These keep one request from walking an unbounded amount
// of history or loading a huge blob into memory.
const (
	// maxBlobView is the largest blob shown inline; bigger ones link to raw.
	maxBlobView = 4 << 20
	// lastChangeWalk bounds the history walked to date a tree's entries.
	lastChangeWalk = 2000
	// commitsPerPage on the commits page.
	commitsPerPage = 50
	// maxCommitsSkip bounds pagination depth (page * commitsPerPage).
	maxCommitsSkip = 50_000
	// pathScanMax bounds the commits examined for one page of a path's
	// history; pathWalkBudget bounds the time, well inside the page
	// deadline. The whole Go repository (70,000 commits) takes about 3s.
	pathScanMax    = 250_000
	pathWalkBudget = 10 * time.Second
)

var (
	errNoRef     = errors.New("no such ref or commit")
	errNoPath    = errors.New("no such path")
	errEmptyRepo = errors.New("repository is empty")
)

// rev is a resolved revision: what the user asked for and the commit it
// names.
type rev struct {
	Name   string                 // as shown: branch/tag name or short hash
	Query  string                 // value for ?h= ("" means HEAD, so links stay short)
	Ref    plumbing.ReferenceName // full ref, if it was one
	Commit *object.Commit
}

// resolveRev turns ?h= into a commit. "" means HEAD. Accepted: a branch, a
// tag (peeled to its commit), a full ref name, or a (possibly abbreviated)
// commit hash.
func resolveRev(r *git.Repository, h string) (*rev, error) {
	if r == nil {
		return nil, errNoRef
	}
	h = strings.TrimSpace(h)
	if h == "" {
		target, hash, ok := gitutil.ResolveHEAD(r.Storer)
		if !ok {
			return nil, errEmptyRepo // HEAD is unborn
		}
		c, err := gitutil.PeelToCommit(r.Storer, hash)
		if err != nil {
			return nil, errEmptyRepo
		}
		return &rev{Name: target.Short(), Ref: target, Commit: c}, nil
	}
	if len(h) > 256 || strings.ContainsAny(h, "\x00\n\r") {
		return nil, errNoRef
	}

	candidates := []plumbing.ReferenceName{
		plumbing.NewBranchReferenceName(h),
		plumbing.NewTagReferenceName(h),
	}
	if strings.HasPrefix(h, "refs/heads/") || strings.HasPrefix(h, "refs/tags/") {
		candidates = append([]plumbing.ReferenceName{plumbing.ReferenceName(h)}, candidates...)
	}
	for _, name := range candidates {
		ref, err := r.Reference(name, true)
		if err != nil {
			continue
		}
		c, err := gitutil.PeelToCommit(r.Storer, ref.Hash())
		if err != nil {
			continue
		}
		return &rev{Name: name.Short(), Query: h, Ref: name, Commit: c}, nil
	}

	if isHex(h) && len(h) >= 4 && len(h) <= 40 {
		var hash plumbing.Hash
		if len(h) == 40 {
			hash = plumbing.NewHash(h)
		} else {
			hp, err := r.ResolveRevision(plumbing.Revision(h))
			if err != nil || hp == nil {
				return nil, errNoRef
			}
			hash = *hp
		}
		c, err := gitutil.PeelToCommit(r.Storer, hash)
		if err != nil {
			return nil, errNoRef
		}
		return &rev{Name: shortHash(c.Hash.String()), Query: c.Hash.String(), Commit: c}, nil
	}
	return nil, errNoRef
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// cleanPath normalizes a repo path from a URL: no leading or trailing
// slashes, no "." or ".." components. "" is the root.
func cleanPath(p string) (string, bool) {
	p = strings.Trim(p, "/")
	if p == "" {
		return "", true
	}
	for part := range strings.SplitSeq(p, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, 0) {
			return "", false
		}
	}
	return p, true
}

// treeEntry is one row of a tree listing.
type treeEntry struct {
	Name      string
	Path      string
	Dir       bool
	Submodule bool
	Symlink   bool
	Size      int64
	Hash      plumbing.Hash
	Last      *lastChange // may be nil if history was too long to tell
}

// lastChange is the commit that last touched a path.
type lastChange struct {
	Hash    string    `json:"h"`
	Subject string    `json:"s"`
	When    time.Time `json:"t"`
}

// listTree returns dir's entries in c, directories first, then by name.
func listTree(c *object.Commit, dir string) ([]treeEntry, error) {
	root, err := c.Tree()
	if err != nil {
		return nil, err
	}
	t := root
	if dir != "" {
		if t, err = root.Tree(dir); err != nil {
			return nil, errNoPath
		}
	}
	out := make([]treeEntry, 0, len(t.Entries))
	for _, e := range t.Entries {
		te := treeEntry{Name: e.Name, Path: path.Join(dir, e.Name), Hash: e.Hash}
		switch e.Mode {
		case filemode.Dir:
			te.Dir = true
		case filemode.Submodule:
			te.Submodule = true
		case filemode.Symlink:
			te.Symlink = true
		}
		if !te.Dir && !te.Submodule {
			if sz, err := t.Size(e.Name); err == nil {
				te.Size = sz
			}
		}
		out = append(out, te)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// subtreeHashes maps entry name → hash for dir in c's tree. A missing dir
// gives an empty map (the dir didn't exist in that commit).
func subtreeHashes(c *object.Commit, dir string) map[string]plumbing.Hash {
	out := map[string]plumbing.Hash{}
	t, err := c.Tree()
	if err != nil {
		return out
	}
	if dir != "" {
		if t, err = t.Tree(dir); err != nil {
			return out
		}
	}
	for _, e := range t.Entries {
		out[e.Name] = e.Hash
	}
	return out
}

// lastChanges finds, for each entry of dir, the newest commit (following
// first parents from c) that changed it. The walk is bounded by
// lastChangeWalk commits; entries not resolved by then are left out.
// Results are cached by commit and dir, which never go stale: also when the
// bound was hit, since the same walk would stop at the same place again.
// Only a walk cut short by the request ending or by an unreadable parent
// isn't remembered.
func (s *Server) lastChanges(ctx context.Context, r *git.Repository, repoName string, c *object.Commit, dir string, names []string) map[string]*lastChange {
	key := store.KeyLastChange(repoName, c.Hash.String(), dir)
	cached := map[string]*lastChange{}
	if s.opts.Store != nil {
		if err := s.opts.Store.Get(key, &cached); err == nil {
			return cached
		}
	}

	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	out := make(map[string]*lastChange, len(names))
	dirWalker := gitutil.NewPathWalker(r.Storer, dir)
	cur := c
	for i := 0; i < lastChangeWalk && len(want) > 0; i++ {
		if ctx.Err() != nil {
			return out // not cached: a later request may get further
		}
		var parent *object.Commit
		if cur.NumParents() > 0 {
			p, err := cur.Parent(0)
			if err != nil {
				// Can't read further back (a missing or damaged object, or
				// a read error). Show what was found, but don't cache it:
				// the answer is incomplete and a later read may succeed.
				s.log.Debug("last changes: stopped on parent", "repo", repoName, "commit", cur.Hash.String(), "err", err)
				return out
			}
			parent = p
		}
		// Most commits don't touch this directory at all: comparing its
		// tree hash settles that without reading the entries.
		if parent == nil || !dirWalker.Same(cur, parent) {
			curHashes, parentHashes := subtreeHashes(cur, dir), map[string]plumbing.Hash{}
			if parent != nil {
				parentHashes = subtreeHashes(parent, dir)
			}
			for n := range want {
				if parent == nil || curHashes[n] != parentHashes[n] {
					out[n] = &lastChange{Hash: cur.Hash.String(), Subject: subject(cur.Message), When: cur.Committer.When}
					delete(want, n)
				}
			}
		}
		if parent == nil {
			break
		}
		cur = parent
	}
	if s.opts.Store != nil {
		_ = s.opts.Store.Put(key, out, 0)
	}
	return out
}

// subject is the first line of a commit message.
func subject(msg string) string {
	msg = strings.TrimLeft(msg, "\n")
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	return strings.TrimSpace(msg)
}

// body is a commit message without its subject line.
func body(msg string) string {
	msg = strings.TrimLeft(msg, "\n")
	i := strings.IndexByte(msg, '\n')
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(msg[i+1:])
}

// readBlob loads a file from c. It returns the content (nil when the file
// is bigger than limit) and the full size.
func readBlob(c *object.Commit, p string, limit int64) ([]byte, int64, error) {
	f, err := c.File(p)
	if err != nil {
		return nil, 0, errNoPath
	}
	if f.Size > limit {
		return nil, f.Size, nil
	}
	b, err := gitutil.ReadBlob(&f.Blob, limit)
	return b, f.Size, err
}

// isDir reports whether p is a directory in c.
func isDir(c *object.Commit, p string) bool {
	if p == "" {
		return true
	}
	t, err := c.Tree()
	if err != nil {
		return false
	}
	e, err := t.FindEntry(p)
	return err == nil && e.Mode == filemode.Dir
}

// refInfo is a branch or tag for the refs page and the ref picker.
type refInfo struct {
	Name    string
	Query   string // value for ?h=: the full ref for tags, see listRefs
	Hash    string
	Subject string
	When    time.Time
	Head    bool
}

// listRefs returns branches (newest first) and tags (newest first).
func listRefs(r *git.Repository) (branches, tags []refInfo, err error) {
	headTarget := gitutil.HeadTarget(r.Storer)
	iter, err := r.References()
	if err != nil {
		return nil, nil, err
	}
	err = iter.ForEach(func(ref *plumbing.Reference) error {
		if ref.Type() != plumbing.HashReference {
			return nil
		}
		n := ref.Name()
		if !n.IsBranch() && !n.IsTag() {
			return nil
		}
		c, err := gitutil.PeelToCommit(r.Storer, ref.Hash())
		if err != nil {
			return nil // a tag of a tree or blob: skip it
		}
		// A branch wins over a tag of the same short name in resolveRev,
		// so tag links carry the full ref name to reach the tag.
		query := n.Short()
		if n.IsTag() {
			query = n.String()
		}
		ri := refInfo{Name: n.Short(), Query: query, Hash: c.Hash.String(), Subject: subject(c.Message), When: c.Committer.When, Head: n == headTarget}
		if n.IsBranch() {
			branches = append(branches, ri)
		} else {
			tags = append(tags, ri)
		}
		return nil
	})
	if err != nil && !errors.Is(err, storer.ErrStop) {
		return nil, nil, err
	}
	byTime := func(s []refInfo) {
		sort.SliceStable(s, func(i, j int) bool {
			if !s[i].When.Equal(s[j].When) {
				return s[i].When.After(s[j].When)
			}
			return s[i].Name < s[j].Name
		})
	}
	byTime(branches)
	byTime(tags)
	return branches, tags, nil
}

// pathPage lists up to n commits that changed p (history simplified as
// `git log -- p` does), newest first from c, skipping skip. more says there
// are further pages; partial says the walk stopped early (pathScanMax
// commits, or pathWalkBudget) so older history may touch p too.
func pathPage(ctx context.Context, r *git.Repository, c *object.Commit, p string, skip, n int) (out []*object.Commit, more, partial bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, pathWalkBudget)
	defer cancel()
	i := 0
	_, complete, err := gitutil.PathLog(ctx, r.Storer, c.Hash, p, pathScanMax, func(c *object.Commit) error {
		if i >= skip {
			if len(out) == n {
				more = true
				return gitutil.ErrStop
			}
			out = append(out, c)
		}
		i++
		return nil
	})
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return out, false, true, nil
	case err != nil:
		return nil, false, false, err
	}
	return out, more, !complete, nil
}
