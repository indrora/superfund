package app

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/log/v2"
)

// Each listener gets the whole grace period, however long the other takes:
// a shared deadline used to leave SSH nothing after a slow HTTP drain.
func TestShutdownSeparateGrace(t *testing.T) {
	old := shutdownGrace
	shutdownGrace = 300 * time.Millisecond
	t.Cleanup(func() { shutdownGrace = old })

	a := &App{Log: log.New(io.Discard)}
	var sshLeft atomic.Int64
	slowHTTP := stopper{name: "http", stop: func(ctx context.Context) error {
		<-ctx.Done() // a clone that never finishes
		return ctx.Err()
	}}
	ssh := stopper{name: "ssh", stop: func(ctx context.Context) error {
		dl, _ := ctx.Deadline()
		sshLeft.Store(int64(time.Until(dl)))
		<-ctx.Done() // a session that never ends
		return ctx.Err()
	}}
	start := time.Now()
	a.shutdown(slowHTTP, ssh)
	if left := time.Duration(sshLeft.Load()); left < 200*time.Millisecond {
		t.Errorf("ssh got %v of its %v grace", left, shutdownGrace)
	}
	// Both use their whole grace: one after the other would take twice it.
	if took := time.Since(start); took > shutdownGrace*3/2 {
		t.Errorf("shutdown took %v; listeners didn't stop concurrently", took)
	}
}

// A request still running when the grace period ends is cut off, and the
// HTTP stopper returns only after its handler has.
func TestStopHTTPWaitsForHandlers(t *testing.T) {
	a := &App{Log: log.New(io.Discard)}
	started := make(chan struct{})
	var finished atomic.Bool
	srv := &http.Server{Handler: a.trackHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()               // Close cancels it
		time.Sleep(100 * time.Millisecond) // e.g. writing an event
		finished.Store(true)
	}))}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(l) }()
	go func() {
		resp, err := http.Get("http://" + l.Addr().String() + "/")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_ = a.stopHTTP(srv).stop(ctx)
	if !finished.Load() {
		t.Error("stopHTTP returned while a handler was still running")
	}
}

// A request whose handler starts once stopHTTP has waited for the others
// (an accepted connection racing the close) is refused with a 503 rather
// than run while the store is being closed.
func TestLateRequestRefused(t *testing.T) {
	a := &App{Log: log.New(io.Discard)}
	var ran atomic.Bool
	h := a.trackHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ran.Store(true) }))
	srv := &http.Server{Handler: h}
	if err := a.stopHTTP(srv).stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if ran.Load() || rec.Code != http.StatusServiceUnavailable {
		t.Errorf("late request: ran %v, status %d", ran.Load(), rec.Code)
	}
}
