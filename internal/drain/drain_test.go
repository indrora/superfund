package drain

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Wait waits for running handlers, and a handler that tries to start once
// Wait has begun is refused rather than left running unwaited.
func TestWaitRefusesLateHandlers(t *testing.T) {
	var tr Tracker
	if !tr.Start() {
		t.Fatal("Start refused before Wait")
	}
	var finished atomic.Bool
	go func() {
		time.Sleep(50 * time.Millisecond)
		finished.Store(true)
		tr.Done()
	}()
	if err := tr.Wait(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if !finished.Load() {
		t.Error("Wait returned while a handler was running")
	}
	if tr.Start() {
		t.Error("Start accepted a handler after Wait")
	}
	if err := tr.Wait(time.Second); err != nil {
		t.Errorf("second Wait: %v", err)
	}
}

func TestWaitTimeout(t *testing.T) {
	var tr Tracker
	tr.Start()
	err := tr.Wait(20 * time.Millisecond)
	if err == nil {
		t.Fatal("Wait returned nil with a handler still running")
	}
	if tr.Running() != 1 {
		t.Errorf("Running = %d", tr.Running())
	}
	tr.Done()
	if err := tr.Wait(time.Second); err != nil {
		t.Errorf("Wait after Done: %v", err)
	}
}

// Handlers starting while Wait runs: each is either refused or waited for,
// never left running after Wait returns. Run with -race.
func TestStartDuringWait(t *testing.T) {
	for range 50 {
		var tr Tracker
		var running atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if !tr.Start() {
					return
				}
				running.Add(1)
				time.Sleep(time.Millisecond)
				running.Add(-1)
				tr.Done()
			})
		}
		if err := tr.Wait(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		if n := running.Load(); n != 0 {
			t.Fatalf("%d handlers still running after Wait", n)
		}
		wg.Wait()
	}
}
