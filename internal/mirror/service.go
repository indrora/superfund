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

	mu      sync.Mutex
	running map[string]bool
	// next is when each mirror is due again according to its last attempt
	// in this process. It backs up the stored state: if that can't be read
	// or saved, the mirror would look never-synced and be picked on every
	// tick, ahead of every other mirror.
	next map[string]time.Time
}

// New makes the service. Call Run to start scheduling.
func New(opts Options) (*Service, error) {
	if opts.Repos == nil || opts.Store == nil || opts.Config == nil {
		return nil, errors.New("mirror: missing dependency")
	}
	if opts.Log == nil {
		opts.Log = log.Default()
	}
	return &Service{opts: opts, log: opts.Log, running: map[string]bool{}, next: map[string]time.Time{}}, nil
}

// Run schedules syncs until ctx ends. The mirror list and cadences are read
// from the config on every tick, so reloads apply without a restart.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(tick)
	defer t.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		if name := s.nextDue(time.Now()); name != "" {
			wg.Go(func() {
				if _, err := s.sync(ctx, name, events.SystemActor); err != nil && ctx.Err() == nil {
					s.log.Warn("mirror sync failed", "mirror", name, "err", err)
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// nextDue picks the most overdue mirror that isn't already syncing.
func (s *Service) nextDue(now time.Time) string {
	cfg := s.opts.Config()
	best, bestAt := "", time.Time{}
	for i := range cfg.Repos.Mirror {
		name := cfg.Repos.Mirror[i].Name
		s.mu.Lock()
		busy, tried := s.running[name], s.next[name]
		s.mu.Unlock()
		if busy {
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

// SyncNow syncs a mirror immediately and waits for the result (functl
// mirror sync). It waits for a sync already in progress to finish first.
func (s *Service) SyncNow(ctx context.Context, name string, actor events.Actor) (events.MirrorSyncData, error) {
	return s.sync(ctx, name, actor)
}

// Running reports whether a sync of name is in progress.
func (s *Service) Running(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[name]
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
// publish a mirror.sync event if anything changed or it failed.
func (s *Service) sync(ctx context.Context, name string, actor events.Actor) (events.MirrorSyncData, error) {
	m, cfg, ok := s.mirrorConfig(name)
	if !ok {
		return events.MirrorSyncData{}, fmt.Errorf("%w: %s", ErrNotMirror, name)
	}
	s.mu.Lock()
	s.running[name] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, name)
		s.mu.Unlock()
	}()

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
	s.mu.Unlock()
	return s.opts.Store.Delete(store.KeyMirrorState(name))
}
