package mirror

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/go-git/go-git/v5/plumbing"

	"github.com/indrora/superfund/internal/config"
	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/store"
)

// service builds a Service over e's local side with the given mirrors, all
// pointing at e's upstream.
func (e *env) service(names ...string) *Service {
	e.t.Helper()
	cfg := config.Default()
	for _, n := range names {
		cfg.Repos.Mirror = append(cfg.Repos.Mirror, config.MirrorConfig{Name: n, Upstream: e.url})
	}
	s, err := New(Options{Repos: e.repos, Store: e.store, Config: func() *config.Config { return cfg }, Log: log.New(io.Discard)})
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// A mirror whose saved state can't be decoded still syncs, and its state
// is replaced, so it isn't due again on the next tick.
func TestSyncUnreadableState(t *testing.T) {
	e := newEnv(t)
	a := e.commit("a", plumbing.ZeroHash, e.clock)
	e.setUp("refs/heads/main", a)
	// A JSON string where an object belongs: Get fails to decode it.
	if err := e.store.Put(store.KeyMirrorState("mirror"), "garbage", 0); err != nil {
		t.Fatal(err)
	}
	s := e.service("mirror")
	if _, err := s.State("mirror"); err == nil {
		t.Fatal("corrupt state read back without error")
	}
	now := time.Now()
	if got := s.nextDue(now); got != "mirror" {
		t.Fatalf("nextDue = %q, want mirror", got)
	}
	if _, err := s.sync(context.Background(), "mirror", events.SystemActor); err != nil {
		t.Fatalf("sync with unreadable state: %v", err)
	}
	if got := e.refs()["refs/heads/main"]; got != a.String()[:7] {
		t.Errorf("main = %q, want %s", got, a.String()[:7])
	}
	st, err := s.State("mirror")
	if err != nil || st.LastSuccess.IsZero() {
		t.Errorf("state after sync = %+v, %v", st, err)
	}
	if got := s.nextDue(now); got != "" {
		t.Errorf("nextDue after sync = %q, want nothing due", got)
	}
}

// A mirror has one sync at a time however it is asked for: Start while one
// runs joins it, and SyncNow waits for it rather than starting another.
// A caller that stops waiting doesn't stop the sync.
func TestStartJoinsRunningSync(t *testing.T) {
	e := newEnv(t)
	a := e.commit("a", plumbing.ZeroHash, e.clock)
	e.setUp("refs/heads/main", a)
	s := e.service("mirror")

	if _, err := s.Start("nope", events.SystemActor); !errors.Is(err, ErrNotMirror) {
		t.Errorf("Start of an unknown mirror: %v", err)
	}

	// Holding the repo lock parks the sync just after it starts.
	unlock := e.repos.Lock("mirror")
	started, err := s.Start("mirror", events.SystemActor)
	if err != nil || !started {
		t.Fatalf("Start = %v, %v", started, err)
	}
	if !s.Running("mirror") {
		t.Error("not running after Start")
	}
	if st, _ := s.MirrorStatus("mirror"); st.Sync != Syncing {
		t.Errorf("status while running = %q", st.Sync)
	}
	if started, err := s.Start("mirror", events.SystemActor); err != nil || started {
		t.Errorf("second Start = %v, %v; want joined", started, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, joined, err := s.SyncNow(ctx, "mirror", events.SystemActor)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || !joined {
		t.Errorf("SyncNow that gave up = joined %v, %v", joined, err)
	}

	unlock()
	res, joined, err := s.SyncNow(context.Background(), "mirror", events.SystemActor)
	if err != nil || !joined {
		t.Fatalf("SyncNow = joined %v, %v", joined, err)
	}
	if len(res.Added) != 1 {
		t.Errorf("result = %+v, want main added", res)
	}
	if s.Running("mirror") {
		t.Error("still running after the sync ended")
	}
	if got := e.refs()["refs/heads/main"]; got != a.String()[:7] {
		t.Errorf("main = %q", got)
	}
	// Exactly one sync ran: the joined calls didn't start their own.
	if st, _ := s.State("mirror"); st.LastSuccess.IsZero() {
		t.Error("no successful sync recorded")
	}

	// With nothing running, SyncNow starts one of its own.
	if _, joined, err := s.SyncNow(context.Background(), "mirror", events.SystemActor); err != nil || joined {
		t.Errorf("idle SyncNow = joined %v, %v", joined, err)
	}
}

// Run's shutdown covers every sync, including one an admin started: it is
// cancelled and waited for, and later requests are refused.
func TestShutdownWaitsForStartedSyncs(t *testing.T) {
	e := newEnv(t)
	e.setUp("refs/heads/main", e.commit("a", plumbing.ZeroHash, e.clock))
	s := e.service("mirror")
	ctx, stop := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() { s.Run(ctx); close(ran) }()

	unlock := e.repos.Lock("mirror")
	if _, err := s.Start("mirror", events.Actor{Name: "admin"}); err != nil {
		t.Fatal(err)
	}
	stop()
	select {
	case <-ran:
		t.Fatal("Run returned while a sync was still running")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("Run didn't return after the sync could end")
	}
	if s.Running("mirror") {
		t.Error("sync still listed after shutdown")
	}
	// The sync ran under the cancelled service context, so it failed
	// rather than fetching.
	if st, _ := s.State("mirror"); st.LastError == "" {
		t.Errorf("state after a cancelled sync = %+v", st)
	}
	if _, err := s.Start("mirror", events.SystemActor); !errors.Is(err, ErrStopped) {
		t.Errorf("Start after shutdown: %v", err)
	}
}

// When state can be neither read nor saved, each mirror is still tried
// once per cadence: a failing one isn't picked on every tick, and it
// doesn't keep the others from their turn.
func TestNextDueWithoutStore(t *testing.T) {
	e := newEnv(t)
	s := e.service("mirror", "other")
	_ = e.store.Close() // every Get and Put now fails
	now := time.Now()
	for _, want := range []string{"mirror", "other", ""} {
		got := s.nextDue(now)
		if got != want {
			t.Fatalf("nextDue = %q, want %q", got, want)
		}
		if got == "" {
			break
		}
		if _, err := s.sync(context.Background(), got, events.SystemActor); err == nil {
			t.Fatalf("sync of %s with a closed store succeeded", got)
		}
	}
}

// The startup sweep makes a mirror due at once when it was left out of
// step, even though its stored next sync is a cadence away: after a failed
// sync, or one a shutdown cut short. A mirror in step is left to its
// schedule.
func TestSweepMarksMirrorsBehind(t *testing.T) {
	e := newEnv(t)
	a := e.commit("a", plumbing.ZeroHash, e.clock)
	e.setUp("refs/heads/main", a)
	s := e.service("mirror", "other")
	now := time.Now()
	put := func(name string, st State) {
		t.Helper()
		if err := e.store.Put(store.KeyMirrorState(name), st, 0); err != nil {
			t.Fatal(err)
		}
	}
	// "mirror" was being synced when the server stopped; "other" is fine.
	put("mirror", State{LastAttempt: now.Add(-time.Minute), NextSync: now.Add(23 * time.Hour), LastError: "context canceled"})
	put("other", State{LastAttempt: now.Add(-time.Minute), LastSuccess: now.Add(-time.Minute), NextSync: now.Add(23 * time.Hour)})

	if got := s.nextDue(now); got != "" {
		t.Fatalf("before the sweep nextDue = %q, want nothing due", got)
	}
	behind, total := s.sweep(now)
	if len(behind) != 1 || behind[0] != "mirror" || total != 2 {
		t.Fatalf("sweep = %v of %d, want [mirror] of 2", behind, total)
	}
	if got := s.nextDue(now); got != "mirror" {
		t.Fatalf("after the sweep nextDue = %q, want mirror", got)
	}

	// The sync it asked for settles it: the mirror isn't due again.
	if _, _, err := s.SyncNow(context.Background(), "mirror", events.SystemActor); err != nil {
		t.Fatal(err)
	}
	if got := s.nextDue(now); got != "" {
		t.Errorf("after the sync nextDue = %q, want nothing due", got)
	}
	if st, _ := s.State("mirror"); st.LastError != "" || st.LastSuccess.IsZero() {
		t.Errorf("state after the sync = %+v", st)
	}
	if got := e.refs()["refs/heads/main"]; got != a.String()[:7] {
		t.Errorf("main = %q, want %s", got, a.String()[:7])
	}
}

// Run sweeps before it schedules: a mirror whose last sync failed is
// synced straight away at startup, not a cadence later.
func TestRunSweepsAtStartup(t *testing.T) {
	e := newEnv(t)
	e.setUp("refs/heads/main", e.commit("a", plumbing.ZeroHash, e.clock))
	s := e.service("mirror")
	now := time.Now()
	failed := State{LastAttempt: now.Add(-time.Minute), NextSync: now.Add(23 * time.Hour), LastError: "context canceled"}
	if err := e.store.Put(store.KeyMirrorState("mirror"), failed, 0); err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() { s.Run(ctx); close(ran) }()
	defer func() { stop(); <-ran }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if st, _ := s.State("mirror"); !st.LastSuccess.IsZero() && st.LastError == "" {
			return
		}
		if time.Now().After(deadline) {
			st, _ := s.State("mirror")
			t.Fatalf("the mirror wasn't synced at startup; state %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
