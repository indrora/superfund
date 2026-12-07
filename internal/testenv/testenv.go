// Package testenv sets up the pieces most package tests need: an in-memory
// store, a repo.Manager on it, and an event log and bus.
//
// It imports store, repo and events, so their own in-package tests can't use
// it (that would be an import cycle); everything above them can.
package testenv

import (
	"io"
	"testing"

	"charm.land/log/v2"

	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/repo"
	"github.com/indrora/superfund/internal/store"
)

// Repos opens an in-memory store (closed when the test ends) and a
// repo.Manager keeping repositories under dir. A nil logger discards.
func Repos(t testing.TB, dir string, logger *log.Logger) (*repo.Manager, *store.Store) {
	t.Helper()
	if logger == nil {
		logger = log.New(io.Discard)
	}
	st, err := store.Open("", logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m, err := repo.NewManager(dir, st, logger)
	if err != nil {
		t.Fatal(err)
	}
	return m, st
}

// Events returns an event log on st that records every repository's events
// in the global log, and a bus recording to it (closed when the test ends).
// A nil logger discards.
func Events(t testing.TB, st *store.Store, logger *log.Logger) (*events.Log, *events.Bus) {
	t.Helper()
	if st == nil {
		t.Fatal("testenv.Events: nil store")
	}
	if logger == nil {
		logger = log.New(io.Discard)
	}
	evlog := events.NewLog(st, 0, func(string) bool { return true })
	bus := events.NewBus(evlog, logger)
	t.Cleanup(bus.Close)
	return evlog, bus
}
