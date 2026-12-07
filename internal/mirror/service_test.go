package mirror

import (
	"context"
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
