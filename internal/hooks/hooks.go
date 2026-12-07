// Package hooks runs in-repo post-push hooks (DESIGN.md §9): after a push,
// .superfund/post-push from each updated ref's new tree runs in a throwaway
// checkout, with a clean environment, a timeout, and (on Unix) dropped
// privileges.
package hooks

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/oklog/ulid/v2"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/gitutil"
	"github.com/indrora/superfund/internal/repo"
)

const (
	// maxQueue bounds the jobs waiting per repo; a push storm beyond it is
	// recorded as skipped rather than piling up without limit.
	maxQueue = 64
	// waitDelay is how long to wait for output pipes after the hook's
	// process tree is gone (or killed).
	waitDelay = 5 * time.Second
	// shuttingDown is the error or skip reason for work stopped by shutdown.
	shuttingDown = "server shutting down"
	// droppedEvents is the skip reason for pushes the bus dropped.
	droppedEvents = "events were dropped: the hook runner fell behind, so hooks for some pushes did not run"
)

// Options are the service's dependencies.
type Options struct {
	Repos  *repo.Manager
	Bus    *events.Bus
	Config func() *config.Config
	Log    *log.Logger
	// LookPath finds interpreters on Windows; exec.LookPath if nil.
	LookPath func(string) (string, error)
}

// job is one ref to run the hook for.
type job struct {
	repo   string
	cmd    events.RefUpdate
	pusher events.Actor
	pushID string
}

// Service subscribes to push events and runs hooks.
type Service struct {
	opts Options
	log  *log.Logger

	// credential resolves who hooks run as, once: §9.5 fixes hooks.user
	// and group when the server starts, so a reload doesn't change them.
	credential func() (*Credential, error)

	// The queue: each repo with work has one goroutine (drain) that runs
	// its jobs in push order, and slots bounds how many hooks run at once.
	// slots and runCtx are set once by Run before any job is queued.
	slots  chan struct{}
	runCtx context.Context
	drains sync.WaitGroup

	mu sync.Mutex
	// queues holds each repo's jobs not yet started. A repo has a key,
	// possibly with no jobs, exactly while its drain goroutine is alive.
	queues map[string][]job
	closed bool
}

// New makes the service. If hooks are on, the hooks user is resolved now, and
// a user that can't be honored is an error: startup must fail rather than run
// hooks as someone else (§9.4).
func New(opts Options) (*Service, error) {
	if opts.Repos == nil || opts.Bus == nil || opts.Config == nil {
		return nil, errors.New("hooks: missing dependency")
	}
	if opts.Log == nil {
		opts.Log = log.Default()
	}
	if opts.LookPath == nil {
		opts.LookPath = exec.LookPath
	}
	s := &Service{opts: opts, log: opts.Log, queues: map[string][]job{}}
	s.credential = sync.OnceValues(func() (*Credential, error) {
		cred, warn, err := resolveCredential(opts.Config().Server.Hooks)
		if warn != "" {
			s.log.Warn(warn)
		}
		return cred, err
	})
	// With hooks off at startup, the user is resolved when a reload turns
	// them on and the first hook runs; an error then skips that hook.
	if opts.Config().Server.Hooks.RunHooks {
		if _, err := s.credential(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Run subscribes to the bus and runs hooks until ctx ends. The worker count
// is read once, at start.
func (s *Service) Run(ctx context.Context) {
	sub := s.opts.Bus.Subscribe("hooks", 256)
	s.slots = make(chan struct{}, max(s.opts.Config().Server.Hooks.Workers, 1))
	s.runCtx = ctx

	defer func() {
		// Stop starting jobs, take back the ones still queued, and let the
		// drains finish (a running hook is killed: its ctx is done).
		s.mu.Lock()
		s.closed = true
		// (A running job was already taken off its queue.)
		var left []job
		for _, name := range slices.Sorted(maps.Keys(s.queues)) {
			left = append(left, s.queues[name]...)
		}
		s.queues = map[string][]job{}
		s.mu.Unlock()
		// No drain can start after closed is set (enqueue checks it under
		// mu), so this Wait can't race with drains.Go.
		s.drains.Wait()
		// Queued work is recorded, not silently dropped.
		for _, j := range left {
			s.skip(j, "", shuttingDown)
		}
	}()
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
			s.missed(sub.TakeMissed())
		}
	}
}

// handle turns a push event into jobs. Mirror syncs publish mirror.sync, not
// push, so they never get here: nobody with a key pushed that content.
func (s *Service) handle(ev events.Event) {
	if ev.Type != events.TypePush || ev.Repo == "" {
		return
	}
	var d events.PushData
	if err := ev.Decode(&d); err != nil {
		s.log.Warn("undecodable push event", "repo", ev.Repo, "err", err)
		return
	}
	if !s.enabled(ev.Repo) {
		return
	}
	for _, c := range d.Commands {
		if c.Kind == events.KindDelete || c.New == "" || c.New == plumbing.ZeroHash.String() {
			continue
		}
		s.enqueue(job{repo: ev.Repo, cmd: c, pusher: ev.Actor, pushID: ev.ID})
	}
}

// missed records that hooks didn't run for pushes the bus dropped while we
// were behind. Which refs they updated is gone with them, so the hooks
// can't be run now, but the gap must show in each repo's log.
func (s *Service) missed(evs []events.Event) {
	for _, ev := range evs {
		if ev.Type == events.TypePush && ev.Repo != "" && s.enabled(ev.Repo) {
			s.skip(job{repo: ev.Repo}, "", droppedEvents)
		}
	}
}

// enabled applies §9.1: run_hooks=false wins; otherwise the repo's override.
func (s *Service) enabled(name string) bool {
	if !s.opts.Config().Server.Hooks.RunHooks {
		return false
	}
	meta, err := s.opts.Repos.Get(name)
	if err != nil || meta.Mirror {
		return false
	}
	return meta.Hooks.Enabled == nil || *meta.Hooks.Enabled
}

func (s *Service) enqueue(j job) {
	if !s.push(j) {
		s.skip(j, "", fmt.Sprintf("too many hooks queued for this repository (%d)", maxQueue))
	}
}

// push queues j, starting the repo's drain if it has none; false means the
// repo's queue is full.
func (s *Service) push(j job) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return true
	}
	q, draining := s.queues[j.repo]
	if len(q) >= maxQueue {
		return false
	}
	s.queues[j.repo] = append(q, j)
	if !draining {
		s.drains.Go(func() { s.drain(j.repo) })
	}
	return true
}

// drain runs one repo's jobs one at a time, in push order, each holding a
// worker slot while it runs. It ends when the queue is empty or on shutdown;
// on shutdown the jobs it leaves behind are recorded by Run.
func (s *Service) drain(name string) {
	for {
		s.mu.Lock()
		idle := !s.closed && len(s.queues[name]) == 0
		if idle {
			delete(s.queues, name) // under mu: the next push starts a new drain
		}
		s.mu.Unlock()
		if idle {
			return
		}
		// Wait for a slot with the job still queued, so it counts in
		// QueueDepth and is recorded as skipped if the server stops.
		select {
		case s.slots <- struct{}{}:
		case <-s.runCtx.Done():
			return
		}
		s.mu.Lock()
		if s.closed { // Run has taken the queue back
			s.mu.Unlock()
			<-s.slots
			return
		}
		// Only this goroutine takes from the queue, and Run empties it only
		// once closed, so the job seen above is still there.
		q := s.queues[name]
		j := q[0]
		s.queues[name] = q[1:]
		s.mu.Unlock()

		s.run(s.runCtx, j)
		<-s.slots
	}
}

// QueueDepth is the number of jobs waiting, for functl status.
func (s *Service) QueueDepth() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, q := range s.queues {
		n += len(q)
	}
	return n
}

// settings are the effective per-run limits.
type settings struct {
	timeout   time.Duration
	maxOutput int64
}

func effective(meta repo.Meta, h config.HooksConfig) settings {
	st := settings{timeout: h.Timeout.D(), maxOutput: int64(h.MaxOutput)}
	if meta.Hooks.Timeout != nil && *meta.Hooks.Timeout > 0 {
		st.timeout = meta.Hooks.Timeout.D()
	}
	if meta.Hooks.MaxOutput != nil && *meta.Hooks.MaxOutput > 0 {
		st.maxOutput = int64(*meta.Hooks.MaxOutput)
	}
	if st.timeout <= 0 {
		st.timeout = time.Minute
	}
	return st
}

// run runs the hook for one job, recording hook.run or hook.skipped.
func (s *Service) run(ctx context.Context, j job) {
	// A job taken just as the server began stopping doesn't start.
	if ctx.Err() != nil {
		s.skip(j, "", shuttingDown)
		return
	}
	// Settings may have changed since the job was queued.
	if !s.enabled(j.repo) {
		return
	}
	cfg := s.opts.Config()
	meta, err := s.opts.Repos.Get(j.repo)
	if err != nil {
		return // deleted meanwhile
	}
	st := effective(meta, cfg.Server.Hooks)

	tree, closeRepo, err := s.treeOf(j)
	if err != nil {
		s.log.Warn("hook: can't read pushed tree", "repo", j.repo, "ref", j.cmd.Ref, "err", err)
		return
	}
	// The snapshot keeps the repo's pack files open (OpenRead). The hook only
	// needs it until its tree is checked out, and on Windows open files
	// would block a delete or rename for as long as the hook runs (up to
	// hooks.timeout), so execute releases it early; the defer covers the
	// paths that return before that. Once guards the second call.
	release := sync.OnceFunc(func() { _ = closeRepo() })
	defer release()
	if tree == nil {
		return // a tag pointing at a blob, or similar
	}
	sc, err := findScript(tree, runtime.GOOS, s.opts.LookPath)
	var skip *errSkip
	switch {
	case errors.As(err, &skip):
		s.skip(j, skip.path, skip.reason)
		return
	case err != nil:
		s.log.Warn("hook: can't look for hook", "repo", j.repo, "ref", j.cmd.Ref, "err", err)
		return
	case sc == nil:
		return // no hook in this tree
	}
	cred, err := s.credential()
	if err != nil {
		s.skip(j, sc.Path, err.Error())
		return
	}

	res := events.HookRunData{Ref: j.cmd.Ref, SHA: j.cmd.New, Script: sc.Path,
		Pusher: j.pusher.Name, PushID: j.pushID, Exit: -1}
	start := time.Now()
	s.execute(ctx, j, tree, release, sc, cred, st, &res)
	res.Duration = time.Since(start).Round(time.Millisecond).String()
	if ctx.Err() != nil && res.Error == "" && !res.TimedOut {
		res.Error = shuttingDown
	}
	s.publish(j, events.TypeHookRun, res)
	s.log.Info("hook ran", "repo", j.repo, "ref", j.cmd.Ref, "exit", res.Exit,
		"timed_out", res.TimedOut, "took", res.Duration, "err", res.Error)
}

// execute checks out the tree and runs the script, filling in res. It calls
// release, which closes the repository tree was read from, as soon as the
// checkout is done: nothing after that reads the repository.
func (s *Service) execute(ctx context.Context, j job, tree *object.Tree, release func(), sc *script, cred *Credential, st settings, res *events.HookRunData) {
	dir := filepath.Join(s.opts.Repos.TmpDir(), "hook-"+strings.ToLower(ulid.Make().String()))
	if err := os.Mkdir(dir, 0o700); err != nil {
		res.Error = "checkout: " + err.Error()
		return
	}
	defer removeAll(dir, s.log)

	err := checkout(ctx, tree, dir)
	if release != nil {
		release()
	}
	if err == nil {
		err = handOver(dir, cred)
	}
	if err != nil {
		res.Error = err.Error()
		return
	}
	if ctx.Err() != nil {
		return // stopping: never start a process (run records why)
	}

	// The timeout and shutdown both end the hook through cctx: exec calls
	// cmd.Cancel (set below to kill the whole process tree) once it's done.
	cctx, cancel := context.WithTimeout(ctx, st.timeout)
	defer cancel()
	argv := sc.argv(dir)
	cmd := exec.CommandContext(cctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(baseEnv(dir, sc.ExtraPath),
		"HOME="+dir,
		"SUPERFUND_REPO="+j.repo,
		"SUPERFUND_REF="+j.cmd.Ref,
		"SUPERFUND_OLD="+j.cmd.Old,
		"SUPERFUND_NEW="+j.cmd.New,
		"SUPERFUND_KIND="+j.cmd.Kind,
		"SUPERFUND_PUSHER="+j.pusher.Name,
		"SUPERFUND_PUSHER_FP="+j.pusher.Fingerprint,
		"SUPERFUND_EVENT="+j.pushID,
	)
	old := j.cmd.Old
	if old == "" {
		old = plumbing.ZeroHash.String()
	}
	cmd.Stdin = strings.NewReader(old + " " + j.cmd.New + " " + j.cmd.Ref + "\n")
	out := newCappedBuffer(st.maxOutput)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = waitDelay

	pg, err := newProcGroup(cmd, cred)
	if err != nil {
		res.Error = err.Error()
		return
	}
	defer pg.close()
	// Cancel runs on exec's own goroutine, hence the atomic.
	var timedOut atomic.Bool
	cmd.Cancel = func() error {
		timedOut.Store(errors.Is(cctx.Err(), context.DeadlineExceeded))
		pg.kill()
		return nil
	}
	if err := cmd.Start(); err != nil {
		res.Error = "start: " + err.Error()
		return
	}
	if err := pg.started(); err != nil {
		_ = cmd.Wait()
		res.Error = err.Error()
		return
	}

	// If cctx ended while the process was starting, Cancel may have run
	// before it joined its Job Object (Windows) and killed nothing: kill
	// again now that it has.
	if cctx.Err() != nil {
		_ = cmd.Cancel()
	}
	werr := cmd.Wait()
	res.Output, res.Truncated = out.Result()
	res.TimedOut = timedOut.Load()

	var exitErr *exec.ExitError
	switch {
	case werr == nil:
		res.Exit = 0
	case errors.As(werr, &exitErr):
		res.Exit = exitErr.ExitCode()
	case errors.Is(werr, exec.ErrWaitDelay), cctx.Err() != nil && errors.Is(werr, cctx.Err()):
		// The hook exited but left something holding its output open, or
		// it exited cleanly just as it was being killed.
		res.Exit = cmd.ProcessState.ExitCode()
	default:
		res.Error = werr.Error()
	}
	if res.TimedOut {
		res.Exit = -1
	}
}

// treeOf resolves the job's new sha to a tree, peeling annotated tags.
// A tag of a blob gives a nil tree. The repo is opened with OpenRead (the
// checkout reads every object of the tree); call closeRepo when done.
func (s *Service) treeOf(j job) (tree *object.Tree, closeRepo func() error, err error) {
	r, closeRepo, err := s.opts.Repos.OpenRead(j.repo)
	if err != nil {
		return nil, nil, err
	}
	tree, err = gitutil.PeelToTree(r.Storer, plumbing.NewHash(j.cmd.New))
	if err != nil {
		_ = closeRepo()
		return nil, nil, err
	}
	return tree, closeRepo, nil
}

func (s *Service) skip(j job, path, reason string) {
	s.publish(j, events.TypeHookSkipped, events.HookSkipData{Ref: j.cmd.Ref, SHA: j.cmd.New, Script: path, Reason: reason})
	s.log.Warn("hook skipped", "repo", j.repo, "ref", j.cmd.Ref, "reason", reason)
}

func (s *Service) publish(j job, typ string, data any) {
	ev, err := events.New(typ, j.repo, events.SystemActor, data)
	if err != nil {
		s.log.Error("hook event", "err", err)
		return
	}
	_, _ = s.opts.Bus.Publish(ev)
}

// removeAll deletes a checkout. Windows may hold files briefly after the
// job dies, so retry a little.
func removeAll(dir string, logger *log.Logger) {
	var err error
	for i := range 5 {
		if err = os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(time.Duration(i+1) * 100 * time.Millisecond)
	}
	logger.Warn("can't remove hook checkout; it will go at next startup", "dir", dir, "err", err)
}
