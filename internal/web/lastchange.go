package web

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/indrora/superfund/internal/gitutil"
	"github.com/indrora/superfund/internal/store"
)

// The tree page shows, next to each entry, the commit that last changed it.
// Finding that means walking history back from the commit on show until
// every entry has been seen to change, and in a big repository some entries
// were last touched a hundred thousand commits ago. So the page walks a
// bounded stretch itself, shows what that found, and a background job walks
// the rest and caches it for the next view.
//
// These are variables only so that tests can make them small.
var (
	// lastChangeWalk bounds the history one page view walks to date a
	// tree's entries.
	lastChangeWalk = 2000
	// lastChangeChunk is how many commits the background job walks between
	// saves of its progress, so a restart doesn't begin again.
	lastChangeChunk = 10_000
)

const (
	// lastChangeJobs bounds the background walks running at once. A view
	// that finds them all busy starts none; the next view tries again.
	lastChangeJobs = 2
	// lastChangeTimeout bounds one background walk. Its progress is saved,
	// so a walk cut short carries on from there at the next view.
	lastChangeTimeout = 10 * time.Minute
)

// lastChangeSet is the cached answer for one commit and directory.
type lastChangeSet struct {
	// Entries maps an entry's name to the commit that last changed it.
	// Entries the walk hasn't reached yet are absent.
	Entries map[string]*lastChange `json:"e"`
	// Resume is the next commit the walk has to look at; empty when the
	// walk is finished and Entries is complete.
	Resume string `json:"r,omitempty"`
}

// lastChangeIndex tracks the background walks (compare graphIndex).
type lastChangeIndex struct {
	mu      sync.Mutex
	ctx     context.Context // parent of background work; set by Listen
	running map[string]chan struct{}
	closed  bool // Listen has ended: start nothing new
	wg      sync.WaitGroup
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

// walkLastChanges follows first parents from start and, for each name in
// want, records in out the newest commit that changed that entry of dir,
// taking the name out of want. It looks at no more than limit commits
// (limit <= 0: no bound).
//
// resume is the commit to carry on from, nil when the walk is finished:
// every name is settled, or history ran out. On an error (ctx ended, or a
// parent couldn't be read) resume is the commit the walk stopped at, and
// what out holds so far is still right.
func walkLastChanges(ctx context.Context, st storer.EncodedObjectStorer, dir string, start *object.Commit,
	want map[string]bool, out map[string]*lastChange, limit int) (resume *object.Commit, err error) {
	if start == nil {
		return nil, errors.New("last changes: no commit to start from")
	}
	dirWalker := gitutil.NewPathWalker(st, dir)
	cur := start
	// curHashes is dir's entries in cur, or nil when not read yet. It
	// carries over from one commit to its parent: after a comparison the
	// parent's entries are in hand, and while dir doesn't change they stay
	// the same.
	var curHashes map[string]plumbing.Hash
	for n := 0; len(want) > 0; n++ {
		if limit > 0 && n >= limit {
			return cur, nil
		}
		if err := ctx.Err(); err != nil {
			return cur, err
		}
		if cur.NumParents() == 0 {
			// The first commit: whatever is still wanted came in with it.
			for name := range want {
				out[name] = lastChangeOf(cur)
				delete(want, name)
			}
			return nil, nil
		}
		parent, err := cur.Parent(0)
		if err != nil {
			return cur, err
		}
		// Most commits don't touch this directory at all: comparing its
		// tree hash settles that without reading the entries.
		if !dirWalker.Same(cur, parent) {
			if curHashes == nil {
				curHashes = subtreeHashes(cur, dir)
			}
			parentHashes := subtreeHashes(parent, dir)
			for name := range want {
				if curHashes[name] != parentHashes[name] {
					out[name] = lastChangeOf(cur)
					delete(want, name)
				}
			}
			curHashes = parentHashes
		}
		cur = parent
	}
	return nil, nil
}

func lastChangeOf(c *object.Commit) *lastChange {
	return &lastChange{Hash: c.Hash.String(), Subject: subject(c.Message), When: c.Committer.When}
}

// lastChanges finds, for each entry of dir (names), the newest commit that
// changed it, following first parents from c. This call walks at most
// lastChangeWalk commits; when that isn't enough it returns what it found,
// reports pending, and has the rest worked out in the background, so a
// later view has it all.
//
// Results are cached by commit and dir, which never go stale. A walk cut
// short by the request ending or by an unreadable parent isn't cached: the
// same request may get further next time.
func (s *Server) lastChanges(ctx context.Context, r *git.Repository, repoName string, c *object.Commit, dir string, names []string) (found map[string]*lastChange, pending bool) {
	if r == nil || c == nil {
		return map[string]*lastChange{}, false
	}
	key := store.KeyLastChange(repoName, c.Hash.String(), dir)
	if s.opts.Store != nil {
		var set lastChangeSet
		if err := s.opts.Store.Get(key, &set); err == nil && set.Entries != nil {
			if set.Resume != "" {
				s.lastJobs.finish(s, repoName, c.Hash, dir)
			}
			return set.Entries, set.Resume != ""
		}
	}

	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	set := lastChangeSet{Entries: make(map[string]*lastChange, len(names))}
	resume, err := walkLastChanges(ctx, r.Storer, dir, c, want, set.Entries, lastChangeWalk)
	if err != nil {
		if ctx.Err() == nil {
			// Can't read further back (a missing or damaged object, or a
			// read error). Show what was found.
			s.log.Debug("last changes: walk stopped", "repo", repoName, "commit", c.Hash.String(), "err", err)
		}
		return set.Entries, false
	}
	if resume != nil {
		set.Resume = resume.Hash.String()
	}
	if s.opts.Store == nil {
		return set.Entries, false // nowhere to keep a background walk's answer
	}
	if err := s.opts.Store.Put(key, set, 0); err != nil {
		s.log.Debug("last changes: not cached", "repo", repoName, "err", err)
		return set.Entries, false // the background walk reads its start from the cache
	}
	if set.Resume != "" {
		s.lastJobs.finish(s, repoName, c.Hash, dir)
	}
	return set.Entries, set.Resume != ""
}

// finish has the walk for one commit and directory completed in the
// background, unless that is already under way or too many others are. It
// returns a channel closed when the walk ends, or nil if none was started.
func (x *lastChangeIndex) finish(s *Server, repoName string, commit plumbing.Hash, dir string) <-chan struct{} {
	key := repoName + "\x00" + commit.String() + "\x00" + dir
	x.mu.Lock()
	defer x.mu.Unlock()
	if ch, ok := x.running[key]; ok {
		return ch
	}
	if x.closed || len(x.running) >= lastChangeJobs {
		return nil
	}
	if x.running == nil {
		x.running = map[string]chan struct{}{}
	}
	ch := make(chan struct{})
	x.running[key] = ch
	parent := x.ctx
	if parent == nil {
		parent = context.Background()
	}
	x.wg.Add(1)
	go func() {
		ctx, cancel := context.WithTimeout(parent, lastChangeTimeout)
		defer func() {
			cancel()
			if p := recover(); p != nil {
				s.log.Error("panic dating tree entries", "repo", repoName, "commit", commit.String(), "dir", dir, "panic", p)
			}
			x.mu.Lock()
			delete(x.running, key)
			x.mu.Unlock()
			close(ch)
			x.wg.Done()
		}()
		began := time.Now()
		err := s.finishLastChanges(ctx, repoName, commit, dir)
		switch {
		case err == nil:
			s.log.Debug("tree entries dated", "repo", repoName, "commit", commit.String(), "dir", dir,
				"took", time.Since(began).Round(time.Millisecond))
		case parent.Err() != nil:
			// Shutting down; the progress is saved.
		default:
			s.log.Warn("tree entries not all dated", "repo", repoName, "commit", commit.String(), "dir", dir, "err", err)
		}
	}()
	return ch
}

// finishLastChanges carries the cached walk for commit and dir on to its
// end, saving progress every lastChangeChunk commits.
func (s *Server) finishLastChanges(ctx context.Context, repoName string, commit plumbing.Hash, dir string) error {
	if s.opts.Store == nil || s.opts.Repos == nil {
		return errors.New("no store or repositories")
	}
	r, closeRepo, err := s.opts.Repos.OpenRead(repoName)
	if err != nil {
		return err
	}
	defer func() { _ = closeRepo() }()
	c, err := r.CommitObject(commit)
	if err != nil {
		return err
	}
	// Only the names are needed; listTree would also size every file.
	names := subtreeHashes(c, dir)
	key := store.KeyLastChange(repoName, commit.String(), dir)
	var set lastChangeSet
	if err := s.opts.Store.Get(key, &set); err != nil {
		// Without the cached start there is nothing to carry on from (the
		// repo's cache was flushed, say); the next view starts over.
		return err
	}
	if set.Entries == nil {
		set.Entries = map[string]*lastChange{}
	}
	want := make(map[string]bool, len(names))
	for name := range names {
		if set.Entries[name] == nil {
			want[name] = true
		}
	}
	for set.Resume != "" {
		start, err := r.CommitObject(plumbing.NewHash(set.Resume))
		if err != nil {
			return err
		}
		resume, werr := walkLastChanges(ctx, r.Storer, dir, start, want, set.Entries, lastChangeChunk)
		set.Resume = ""
		if resume != nil {
			set.Resume = resume.Hash.String()
		}
		// Saved also after an error: what was found is right, and Resume
		// says the walk isn't over.
		if err := s.opts.Store.Put(key, set, 0); err != nil {
			return errors.Join(werr, err)
		}
		if werr != nil {
			return werr
		}
	}
	return nil
}
