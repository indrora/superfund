package mirror

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"charm.land/log/v2"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
)

const (
	// tick is how often the scheduler looks for due mirrors. At most one
	// sync starts per tick, which staggers the catch-up after downtime.
	tick = 5 * time.Second
	// syncTimeout bounds one sync, fetch included.
	syncTimeout = 30 * time.Minute
	// jitter spreads syncs by ±10% of the cadence (§11.1).
	jitter = 0.10
)

// ErrNotMirror is returned for a name that isn't a configured mirror.
var ErrNotMirror = errors.New("not a configured mirror")

// ErrStopped is returned for a sync asked for after the service shut down.
var ErrStopped = errors.New("the mirror service has shut down")

// Options are the service's dependencies.
type Options struct {
	Repos  *repo.Manager
	Store  *store.Store
	Bus    *events.Bus
	Config func() *config.Config
	Log    *log.Logger
}

// Service schedules and runs mirror syncs.
type Service struct {
	opts Options
	log  *log.Logger

	mu sync.Mutex
	// running holds the sync in progress for each mirror. A mirror has at
	// most one: the scheduler, functl and mirror add all go through start,
	// which joins a running sync instead of starting a second.
	running map[string]*run
	// next is when each mirror is due again according to its last attempt
	// in this process. It backs up the stored state: if that can't be read
	// or saved, the mirror would look never-synced and be picked on every
	// tick, ahead of every other mirror.
	next map[string]time.Time
	// behind holds the mirrors the startup sweep found out of step (see
	// sweep). Each counts as due at once, whatever its stored next sync,
	// until a sync of it starts.
	behind map[string]bool

	// Every sync runs under ctx, not its caller's context, so an admin's
	// session ending doesn't cancel a sync it started. cancel ends them all
	// when Run returns; wg tracks them so Run returns only after they end.
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	stopped bool // set when Run returns; start refuses after it
}

// run is one sync in progress. res and err are set before done closes.
type run struct {
	done chan struct{}
	res  events.MirrorSyncData
	err  error
}

// New makes the service. Call Run to start scheduling.
func New(opts Options) (*Service, error) {
	if opts.Repos == nil || opts.Store == nil || opts.Config == nil {
		return nil, errors.New("mirror: missing dependency")
	}
	if opts.Log == nil {
		opts.Log = log.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{opts: opts, log: opts.Log, running: map[string]*run{}, next: map[string]time.Time{},
		behind: map[string]bool{}, ctx: ctx, cancel: cancel}, nil
}

// Run schedules syncs until ctx ends, then cancels every sync in progress,
// however it was started, and waits for them. The mirror list and cadences
// are read from the config on every tick, so reloads apply without a
// restart. It begins with a sweep for mirrors left out of step.
func (s *Service) Run(ctx context.Context) {
	stop := context.AfterFunc(ctx, s.cancel)
	defer stop()
	defer s.shutdown() // runs before stop: defers are last in, first out
	if behind, total := s.sweep(time.Now()); len(behind) > 0 {
		s.log.Info("mirror: startup sweep: syncing the mirrors that are behind", "behind", behind, "mirrors", total)
	} else if total > 0 {
		s.log.Info("mirror: startup sweep: every mirror is in step", "mirrors", total)
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		if name := s.nextDue(time.Now()); name != "" {
			if _, _, err := s.start(name, events.SystemActor); err != nil && ctx.Err() == nil {
				s.log.Warn("mirror: sync not started", "mirror", name, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sweep marks every configured mirror that isn't in step with its upstream
// as due now, and returns their names (sorted) and the number of mirrors.
// It is what Run does first.
//
// Without it, only a mirror past its stored next sync is picked up after a
// restart. That misses a mirror whose last sync failed, and in particular
// one whose sync the previous shutdown cut short: both were given a next
// sync a whole cadence away when they failed, so they would sit out of
// sync until then.
//
// The scheduler still starts them one per tick, so a server with many
// mirrors behind doesn't fetch them all at the same moment.
func (s *Service) sweep(now time.Time) (behind []string, total int) {
	cfg := s.opts.Config()
	if cfg == nil {
		return nil, 0
	}
	for i := range cfg.Repos.Mirror {
		name := cfg.Repos.Mirror[i].Name
		// An unreadable state reads as zero: never synced, so behind.
		st, _ := s.State(name)
		if status, _ := st.Status(now, false); status != InSync {
			behind = append(behind, name)
		}
	}
	sort.Strings(behind)
	s.mu.Lock()
	for _, name := range behind {
		s.behind[name] = true
	}
	s.mu.Unlock()
	return behind, len(cfg.Repos.Mirror)
}

// nextDue picks the most overdue mirror that isn't already syncing. A
// mirror the startup sweep found behind is as overdue as one never synced.
func (s *Service) nextDue(now time.Time) string {
	cfg := s.opts.Config()
	best, bestAt := "", time.Time{}
	for i := range cfg.Repos.Mirror {
		name := cfg.Repos.Mirror[i].Name
		s.mu.Lock()
		busy, tried, behind := s.running[name] != nil, s.next[name], s.behind[name]
		s.mu.Unlock()
		if busy {
			continue
		}
		if behind {
			if best == "" || !bestAt.IsZero() {
				best, bestAt = name, time.Time{}
			}
			continue
		}
		// An unreadable state reads as zero; sync reports and replaces it,
		// and tried keeps it from being picked again before its cadence.
		st, _ := s.State(name)
		due := st.NextSync // zero (never synced) is the most overdue of all
		if tried.After(due) {
			due = tried
		}
		if due.After(now) {
			continue
		}
		if best == "" || due.Before(bestAt) {
			best, bestAt = name, due
		}
	}
	return best
}

// State returns a mirror's stored state.
func (s *Service) State(name string) (State, error) {
	var st State
	err := s.opts.Store.Get(store.KeyMirrorState(name), &st)
	if errors.Is(err, store.ErrNotFound) {
		return State{}, nil
	}
	return st, err
}

// Start begins a sync of name in the background and returns at once
// (functl mirror sync, mirror add). started is false when a sync of name
// was already running; that one carries on and no second is started.
func (s *Service) Start(name string, actor events.Actor) (started bool, err error) {
	_, started, err = s.start(name, actor)
	return started, err
}

// SyncNow syncs name and waits for the result (functl mirror sync --wait).
// If a sync of name is already running it waits for that one instead and
// reports joined. When ctx ends first SyncNow returns ctx's error, but the
// sync goes on: it belongs to the service, not to the caller.
func (s *Service) SyncNow(ctx context.Context, name string, actor events.Actor) (res events.MirrorSyncData, joined bool, err error) {
	r, started, err := s.start(name, actor)
	if err != nil {
		return events.MirrorSyncData{}, false, err
	}
	select {
	case <-r.done:
		return r.res, !started, r.err
	case <-ctx.Done():
		return events.MirrorSyncData{}, !started, ctx.Err()
	}
}

// start returns the sync of name in progress, starting one if there is
// none. started reports which.
func (s *Service) start(name string, actor events.Actor) (r *run, started bool, err error) {
	if _, _, ok := s.mirrorConfig(name); !ok {
		return nil, false, fmt.Errorf("%w: %s", ErrNotMirror, name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.running[name]; r != nil {
		return r, false, nil
	}
	if s.stopped {
		return nil, false, ErrStopped
	}
	r = &run{done: make(chan struct{})}
	s.running[name] = r
	// Whoever asked for it, this sync is the one the sweep wanted.
	delete(s.behind, name)
	// Added under mu, after the stopped check: shutdown sets stopped
	// under mu before it waits, so no Add can race its Wait.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		r.res, r.err = s.sync(s.ctx, name, actor)
		if r.err != nil && s.ctx.Err() == nil {
			s.log.Warn("mirror sync failed", "mirror", name, "err", r.err)
		}
		// Off the list before done closes, so a caller woken by done
		// sees Running false.
		s.mu.Lock()
		delete(s.running, name)
		s.mu.Unlock()
		close(r.done)
	}()
	return r, true, nil
}

// shutdown refuses new syncs, cancels those running and waits for them.
func (s *Service) shutdown() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
}

// Running reports whether a sync of name is in progress.
func (s *Service) Running(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[name] != nil
}

func (s *Service) mirrorConfig(name string) (config.MirrorConfig, *config.Config, bool) {
	cfg := s.opts.Config()
	for i := range cfg.Repos.Mirror {
		if cfg.Repos.Mirror[i].Name == name {
			return cfg.Repos.Mirror[i], cfg, true
		}
	}
	return config.MirrorConfig{}, cfg, false
}

// sync runs one sync of name: lock the repo, fetch and apply, record state,
// publish a mirror.sync event if anything changed or it failed. Callers go
// through start, which keeps it to one at a time per mirror.
func (s *Service) sync(ctx context.Context, name string, actor events.Actor) (events.MirrorSyncData, error) {
	m, cfg, ok := s.mirrorConfig(name)
	if !ok {
		return events.MirrorSyncData{}, fmt.Errorf("%w: %s", ErrNotMirror, name)
	}

	// The repo lock serializes this with pushes, renames and deletes, and
	// with another sync of the same mirror.
	unlock := s.opts.Repos.Lock(name)
	defer unlock()

	start := time.Now()
	st, err := s.State(name)
	if err != nil {
		// Refusing to sync would leave the mirror stale for good. Syncing
		// with fresh state is safe: history lives in the repo, not in the
		// state. The cost is that refs we preserved earlier no longer look
		// like ours, so they are preserved once more as "-deleted-" refs.
		s.log.Error("mirror: state unreadable; syncing with fresh state", "mirror", name, "err", err)
		st = State{}
	}
	res, err := s.syncLocked(ctx, name, m, &st, start)
	res.Duration = time.Since(start).Round(time.Millisecond).String()

	st.LastAttempt = start.UTC()
	st.NextSync = start.Add(withJitter(cfg.MirrorCadence(&m).D())).UTC()
	s.mu.Lock()
	s.next[name] = st.NextSync
	s.mu.Unlock()
	if err != nil {
		st.LastError = err.Error()
		res.Error = err.Error()
	} else {
		st.LastError = ""
		st.LastSuccess = start.UTC()
	}
	if perr := s.opts.Store.Put(store.KeyMirrorState(name), st, 0); perr != nil {
		s.log.Error("mirror: save state", "mirror", name, "err", perr)
	}
	if res.Changed() {
		if _, err := s.opts.Repos.BumpRefGen(name); err != nil {
			s.log.Warn("mirror: bump refgen", "mirror", name, "err", err)
		}
	}
	if res.Changed() || err != nil || !actor.System {
		s.publish(name, actor, res)
	}
	if err == nil {
		s.log.Info("mirror synced", "mirror", name, "changed", res.Changed(), "took", res.Duration)
	}
	return res, err
}

func (s *Service) syncLocked(ctx context.Context, name string, m config.MirrorConfig, st *State, now time.Time) (events.MirrorSyncData, error) {
	meta, err := s.opts.Repos.Get(name)
	if err != nil {
		return events.MirrorSyncData{}, err
	}
	if !meta.Mirror {
		return events.MirrorSyncData{}, fmt.Errorf("%s is no longer flagged as a mirror; not syncing it", name)
	}
	r, err := s.opts.Repos.Open(name)
	if err != nil {
		return events.MirrorSyncData{}, err
	}
	auth, err := Auth(m)
	if err != nil {
		return events.MirrorSyncData{}, fmt.Errorf("credentials: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	save := func(st *State) error { return s.opts.Store.Put(store.KeyMirrorState(name), st, 0) }
	return Sync(ctx, r, m, auth, st, save, now)
}

func (s *Service) publish(name string, actor events.Actor, res events.MirrorSyncData) {
	if s.opts.Bus == nil {
		return
	}
	ev, err := events.New(events.TypeMirrorSync, name, actor, res)
	if err == nil {
		_, err = s.opts.Bus.Publish(ev)
	}
	if err != nil {
		s.log.Error("mirror: event not recorded", "mirror", name, "err", err)
	}
}

// withJitter returns d ± jitter, never less than a minute.
func withJitter(d time.Duration) time.Duration {
	if d <= 0 {
		d = 24 * time.Hour
	}
	f := 1 + jitter*(2*rand.Float64()-1)
	return max(time.Duration(float64(d)*f), time.Minute)
}

// Status is one mirror's line in `functl mirror list` and `status`.
type Status struct {
	Config  config.MirrorConfig
	State   State
	Running bool
	// Sync is State.Status at the time of the call; Reason says why when
	// it is OutOfSync.
	Sync   SyncStatus
	Reason string
}

// MirrorStatus returns one configured mirror's status.
func (s *Service) MirrorStatus(name string) (Status, error) {
	m, _, ok := s.mirrorConfig(name)
	if !ok {
		return Status{}, fmt.Errorf("%w: %s", ErrNotMirror, name)
	}
	return s.status(m, time.Now()), nil
}

func (s *Service) status(m config.MirrorConfig, now time.Time) Status {
	// An unreadable state reads as zero: never synced. The next sync
	// replaces it (see sync).
	st, _ := s.State(m.Name)
	out := Status{Config: m, State: st, Running: s.Running(m.Name)}
	out.Sync, out.Reason = st.Status(now, out.Running)
	return out
}

// List returns every configured mirror with its state, sorted by name.
func (s *Service) List() []Status {
	cfg := s.opts.Config()
	now := time.Now()
	out := make([]Status, 0, len(cfg.Repos.Mirror))
	for _, m := range cfg.Repos.Mirror {
		out = append(out, s.status(m, now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Config.Name < out[j].Config.Name })
	return out
}

// Forget drops a mirror's state (after mirror del / convert).
func (s *Service) Forget(name string) error {
	s.mu.Lock()
	delete(s.next, name)
	delete(s.behind, name)
	s.mu.Unlock()
	return s.opts.Store.Delete(store.KeyMirrorState(name))
}
