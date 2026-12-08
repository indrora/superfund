package search

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"charm.land/log/v2"
	"github.com/sourcegraph/zoekt"
	zsearch "github.com/sourcegraph/zoekt/search"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/kmutex"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
)

// indexTimeout bounds one repo's indexing run.
const indexTimeout = 30 * time.Minute

// Options are the service's dependencies.
type Options struct {
	Dir    string // shard directory (root/index)
	Repos  *repo.Manager
	Store  *store.Store
	Bus    *events.Bus // optional: drives indexing from push/mirror/repo events
	Config func() *config.Config
	Log    *log.Logger
}

// Service indexes repos in the background and answers searches.
type Service struct {
	opts     Options
	log      *log.Logger
	searcher zoekt.Streamer
	locks    kmutex.KMutex // one index run per repo at a time

	mu      sync.Mutex
	tasks   map[string]*task // runs not started yet, at most one per repo
	running int
	// indexing counts the runs of each repo that hold its lock now (at
	// most one; a count keeps a direct IndexRepo call honest too).
	indexing map[string]int
	// queue holds the repos waiting for a worker, oldest first. A queued
	// repo has a task with no timer, and a queued task absorbs further
	// calls, so each repo is in it at most once: it is bounded by the
	// number of repos, never full, and nothing is skipped.
	queue  []string
	wake   chan struct{} // capacity 1: "queue may be non-empty"
	closed bool
}

// task is a repo's index run that hasn't started: debouncing while timer
// is set, then waiting in queue for a worker.
type task struct {
	timer *time.Timer
	force bool // the run ignores "nothing changed"
}

// New opens the shard directory and its searcher. Call Run to start
// indexing.
func New(opts Options) (*Service, error) {
	if opts.Dir == "" || opts.Repos == nil || opts.Config == nil {
		return nil, errors.New("search: missing dependency")
	}
	if opts.Log == nil {
		opts.Log = log.Default()
	}
	if err := os.MkdirAll(opts.Dir, 0o750); err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	// The directory searcher watches the directory and picks up new and
	// removed shards on its own.
	s, err := zsearch.NewDirectorySearcher(opts.Dir)
	if err != nil {
		return nil, fmt.Errorf("search: open index: %w", err)
	}
	return &Service{
		opts: opts, log: opts.Log, searcher: s,
		tasks: map[string]*task{}, indexing: map[string]int{}, wake: make(chan struct{}, 1),
	}, nil
}

// Run starts the workers and the event subscription, and blocks until ctx
// ends. Repos whose index is missing or stale are queued at startup.
func (s *Service) Run(ctx context.Context) {
	workers := max(1, s.opts.Config().Search.Workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() { s.worker(ctx) })
	}
	if s.opts.Bus != nil {
		sub := s.opts.Bus.Subscribe("search", 256)
		wg.Go(func() { s.listen(ctx, sub) })
	}
	s.catchUp()
	<-ctx.Done()
	s.mu.Lock()
	s.closed = true
	for _, t := range s.tasks {
		if t.timer != nil {
			t.timer.Stop()
		}
	}
	s.mu.Unlock()
	wg.Wait()
	s.searcher.Close()
}

// listen turns events into index work (§10.1).
func (s *Service) listen(ctx context.Context, sub *events.Subscription) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-sub.C:
			if !ok {
				return
			}
			s.handle(ev)
		case <-sub.Missed:
			// We fell behind and the bus dropped events. Which pushes,
			// renames or deletes they were doesn't matter: re-check every
			// repo, as at startup.
			s.log.Warn("search: missed events; re-checking every repo", "missed", len(sub.TakeMissed()))
			s.catchUp()
		}
	}
}

func (s *Service) handle(ev events.Event) {
	switch ev.Type {
	case events.TypePush, events.TypeMirrorSync, events.TypeRepoRestore, events.TypeRepoCreate:
		s.Enqueue(ev.Repo, false)
	case events.TypeRepoSet:
		// set-head changes which branch comes first.
		s.Enqueue(ev.Repo, false)
	case events.TypeRepoDelete:
		s.Drop(ev.Repo)
	case events.TypeRepoRename:
		var d events.ChangeData
		if err := ev.Decode(&d); err == nil && d.Before != "" {
			s.Drop(d.Before)
		}
		s.Enqueue(ev.Repo, true)
	}
}

// catchUp queues every repo, and every repo that still has shards, for a
// check: the worker reindexes those whose refs changed since they were
// indexed and drops the index of those that no longer exist. It makes up
// for pushes, renames and deletes that happened while search was off or
// whose events were dropped.
func (s *Service) catchUp() {
	metas, err := s.opts.Repos.List()
	if err != nil {
		s.log.Warn("search: list repos", "err", err)
	}
	indexed, err := indexedRepos(s.opts.Dir)
	if err != nil {
		s.log.Warn("search: list shards", "err", err)
	}
	for _, m := range metas {
		indexed[m.Name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(indexed)) {
		s.enqueueNow(name, false)
	}
}

// Enqueue schedules an index run for name after the debounce period
// (search.debounce), restarting the wait if one is already pending, so a
// burst of pushes produces one run. force skips the "nothing changed" check.
func (s *Service) Enqueue(name string, force bool) {
	if name != "" {
		s.schedule(name, force, s.opts.Config().Search.Debounce.D())
	}
}

// enqueueNow hands name to a worker without waiting.
func (s *Service) enqueueNow(name string, force bool) { s.schedule(name, force, 0) }

// schedule queues name for a worker after wait (0: now). A run already
// queued absorbs the call: it hasn't read the refs yet. A debounce in
// progress is restarted, or ended by a call that doesn't wait.
func (s *Service) schedule(name string, force bool, wait time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	t, ok := s.tasks[name]
	if !ok {
		t = &task{}
		s.tasks[name] = t
	}
	t.force = t.force || force
	switch {
	case ok && t.timer == nil: // queued
	case wait > 0 && t.timer != nil:
		t.timer.Reset(wait)
	case wait > 0:
		t.timer = time.AfterFunc(wait, func() { s.schedule(name, false, 0) })
	default:
		if t.timer != nil {
			t.timer.Stop()
			t.timer = nil
		}
		s.queue = append(s.queue, name)
		s.signal()
	}
}

// signal wakes a waiting worker. The send never blocks: a pending wake-up
// already covers this one. Called with s.mu held or not, either is fine.
func (s *Service) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// next takes the oldest queued repo and its force flag. ok is false when
// the queue is empty.
func (s *Service) next() (name string, force, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return "", false, false
	}
	name = s.queue[0]
	s.queue[0] = "" // let the string go
	s.queue = s.queue[1:]
	if len(s.queue) == 0 {
		s.queue = nil // drop the drained backing array
	} else {
		// One wake-up is buffered at most; pass it on so another idle
		// worker picks up the rest.
		s.signal()
	}
	if t := s.tasks[name]; t != nil {
		force = t.force
	}
	delete(s.tasks, name)
	s.running++
	return name, force, true
}

// Reindex queues name now, ignoring the debounce and "nothing changed".
// An empty name reindexes everything.
func (s *Service) Reindex(name string) error {
	if name == "" {
		metas, err := s.opts.Repos.List()
		if err != nil {
			return err
		}
		for _, m := range metas {
			s.enqueueNow(m.Name, true)
		}
		return nil
	}
	if !s.opts.Repos.Exists(name) {
		return fmt.Errorf("%w: %s", repo.ErrNotFound, name)
	}
	s.enqueueNow(name, true)
	return nil
}

// QueueDepth reports pending (debouncing), queued and running runs.
func (s *Service) QueueDepth() (pending, queued, running int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tasks {
		if t.timer != nil {
			pending++
		} else {
			queued++
		}
	}
	return pending, queued, s.running
}

// State returns what was last indexed for a repo.
func (s *Service) State(name string) (State, bool) { return loadState(s.opts.Store, name) }

// Where a repo stands in the index queue (IndexStatus.Queue).
const (
	QueueIdle     = ""         // nothing pending
	QueueWaiting  = "waiting"  // a change came in; debouncing before queueing
	QueueQueued   = "queued"   // waiting for a worker
	QueueIndexing = "indexing" // a run is building its shards now
)

// IndexStatus is where a repo's search index stands.
type IndexStatus struct {
	// Last is the last finished run; Indexed is false if there was none.
	Last    State
	Indexed bool
	// Queue is one of the Queue constants. A repo being indexed that has
	// changed again reports indexing: that comes first.
	Queue string
}

// IndexStatus reports when a repo was last indexed and whether a run is
// pending or in progress.
func (s *Service) IndexStatus(name string) IndexStatus {
	last, ok := s.State(name)
	out := IndexStatus{Last: last, Indexed: ok}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch t := s.tasks[name]; {
	case s.indexing[name] > 0:
		out.Queue = QueueIndexing
	case t != nil && t.timer != nil:
		out.Queue = QueueWaiting
	case t != nil:
		out.Queue = QueueQueued
	}
	return out
}

func (s *Service) worker(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		name, force, ok := s.next()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-s.wake:
			}
			continue
		}
		if err := s.IndexRepo(ctx, name, force); err != nil && ctx.Err() == nil {
			s.log.Warn("search: index failed", "repo", name, "err", err)
		}

		s.mu.Lock()
		s.running--
		s.mu.Unlock()
	}
}

// IndexRepo indexes one repo now. Unless force is set it does nothing when
// the selected refs are exactly what was indexed last time.
func (s *Service) IndexRepo(ctx context.Context, name string, force bool) error {
	unlock := s.locks.Lock(name)
	defer unlock()
	s.mu.Lock()
	s.indexing[name]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.indexing[name]--; s.indexing[name] <= 0 {
			delete(s.indexing, name)
		}
		s.mu.Unlock()
	}()
	// Drop doesn't wait for builds (the event listener must not stall
	// behind one), so a repo deleted or renamed away while this run worked
	// would get its shards and state back. Check again at the end.
	defer func() {
		if _, err := s.opts.Repos.Get(name); errors.Is(err, repo.ErrNotFound) {
			if err := s.Drop(name); err != nil {
				s.log.Warn("search: drop index of a removed repo", "repo", name, "err", err)
			}
		}
	}()
	meta, err := s.opts.Repos.Get(name)
	if errors.Is(err, repo.ErrNotFound) {
		return nil // the deferred check drops its index
	} else if err != nil {
		return err
	}
	r, closeRepo, err := s.opts.Repos.OpenRead(name)
	if err != nil {
		return err
	}
	defer closeRepo()
	cfg := s.opts.Config()
	refs, dropped, err := selectRefs(r, cfg.Search.MaxRefsPerRepo, meta.Mirror)
	if err != nil {
		return err
	}
	prev, _ := loadState(s.opts.Store, name)
	if !force && sameRefs(prev, refs) {
		return nil
	}
	if len(refs) == 0 {
		// Empty repo (or every branch deleted): nothing to search.
		s.saveState(name, State{Refs: map[string]string{}, IndexedAt: time.Now().UTC()})
		return dropShards(s.opts.Dir, name)
	}

	ctx, cancel := context.WithTimeout(ctx, indexTimeout)
	defer cancel()
	// The build keeps the repo's pack files open for as long as it runs (up
	// to indexTimeout). On Windows that blocks deleting or renaming the
	// repo, so give way to one: the move goes through, and the deferred
	// check above drops the index if the repo is gone.
	ctx, giveWay := context.WithCancelCause(ctx)
	defer giveWay(nil)
	go s.giveWayToMoves(ctx, name, giveWay)
	start := time.Now()
	docs, err := buildIndex(ctx, s.opts.Dir, name, r, refs)
	if cause := context.Cause(ctx); err != nil && errors.Is(cause, repo.ErrInUse) {
		err = cause // say why, not just "context canceled"
	}
	st := State{Refs: map[string]string{}, Head: headOf(refs), Docs: docs, IndexedAt: time.Now().UTC(),
		Took: time.Since(start).Round(time.Millisecond).String(), Truncated: dropped}
	for _, ref := range refs {
		st.Refs[ref.Name] = ref.Commit.Hash.String()
	}
	if err != nil {
		st.Error = err.Error()
		s.saveState(name, st)
		return err
	}
	s.saveState(name, st)
	s.log.Info("indexed", "repo", name, "refs", shortList(refs), "docs", docs, "took", st.Took)
	if dropped > 0 {
		s.log.Warn("search: ref cap reached; some refs aren't searchable", "repo", name, "left_out", dropped)
	}
	return nil
}

// drainPoll is how often a build checks whether a move is waiting for it;
// well under repo.DefaultBusyWait.
const drainPoll = 100 * time.Millisecond

// giveWayToMoves cancels a build of repo name (through cancel, with
// repo.ErrInUse as the cause) as soon as a delete or rename of it is waiting
// for readers to close. It returns when ctx is done.
func (s *Service) giveWayToMoves(ctx context.Context, name string, cancel context.CancelCauseFunc) {
	t := time.NewTicker(drainPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.opts.Repos.Draining(name) {
				cancel(fmt.Errorf("%w: %s is being moved; index build abandoned", repo.ErrInUse, name))
				return
			}
		}
	}
}

func (s *Service) saveState(name string, st State) {
	if s.opts.Store == nil {
		return
	}
	if err := s.opts.Store.Put(store.KeyIndexState(name), st, 0); err != nil {
		s.log.Warn("search: save state", "repo", name, "err", err)
	}
}

// Drop removes a repo's shards and index state.
func (s *Service) Drop(name string) error {
	s.mu.Lock()
	if t := s.tasks[name]; t != nil && t.timer != nil { // a queued run finds the repo gone
		t.timer.Stop()
		delete(s.tasks, name)
	}
	s.mu.Unlock()
	if s.opts.Store != nil {
		_ = s.opts.Store.Delete(store.KeyIndexState(name))
	}
	return dropShards(s.opts.Dir, name)
}
