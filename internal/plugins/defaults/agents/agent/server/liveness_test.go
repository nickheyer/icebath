package server

import (
	"context"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
)

// livenessTurn sets up a test run, watchdog, context, and lease starting at began.
func livenessTurn(t *testing.T, limit time.Duration, began time.Time) (*watchdog, context.Context, *turnLease) {
	t.Helper()
	rig := ledgered(t, false)
	r := rig.run(t)
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	r.mu.Lock()
	r.stop, r.halt = stop, ""
	r.mu.Unlock()
	lease := &turnLease{active: true}
	r.progress.stamp()
	r.progress.mu.Lock()
	seen := r.progress.moves
	r.progress.mu.Unlock()
	return &watchdog{a: rig.a, r: r, lease: lease, limit: limit, clock: awake{step: time.Minute, last: began}, seen: seen}, ctx, lease
}

// TestTheWatchdogStopsATurnWithoutProgress verifies that the watchdog halts stalled turns for hooks.StopStalled and stops renewing
// the lease while resetting on progress.
func TestTheWatchdogStopsATurnWithoutProgress(t *testing.T) {
	began := time.Unix(1000, 0)
	w, ctx, lease := livenessTurn(t, 3*time.Minute, began)
	if w.tick(began.Add(time.Minute)) || w.tick(began.Add(2*time.Minute)) {
		t.Fatal("watchdog stopped turn before limit")
	}
	w.r.progress.stamp()
	if w.tick(began.Add(3*time.Minute)) || w.idle != 0 {
		t.Fatalf("idle after progress = %s, want 0", w.idle)
	}
	for minute := 4; minute < 6; minute++ {
		if w.tick(began.Add(time.Duration(minute) * time.Minute)) {
			t.Fatalf("watchdog stopped turn %d minutes after progress, before limit", minute-3)
		}
	}
	if !w.tick(began.Add(6 * time.Minute)) {
		t.Fatalf("watchdog failed to stop turn after %s idle", w.idle)
	}
	if ctx.Err() == nil {
		t.Error("stopped turn context is still active")
	}
	w.r.mu.Lock()
	halt := w.r.halt
	w.r.mu.Unlock()
	if halt != hooks.StopStalled {
		t.Errorf("turn halt = %q, want %q", halt, hooks.StopStalled)
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.active {
		t.Error("lease remained active after turn stopped")
	}
}

// TestTheWatchdogWaitsForWorkThatRunsAndForTheUser verifies that active work, user waits, and system sleep do not trigger false stall stops.
func TestTheWatchdogWaitsForWorkThatRunsAndForTheUser(t *testing.T) {
	began := time.Unix(1000, 0)
	w, ctx, _ := livenessTurn(t, 3*time.Minute, began)
	running := w.r.progress.begin()
	for minute := 1; minute <= 10; minute++ {
		if w.tick(began.Add(time.Duration(minute) * time.Minute)) {
			t.Fatalf("watchdog stopped turn with active work after %d minutes", minute)
		}
	}
	running()
	running()
	w.r.progress.mu.Lock()
	count := w.r.progress.running
	w.r.progress.mu.Unlock()
	if count != 0 {
		t.Fatalf("running count after end = %d, want 0", count)
	}
	w.r.mu.Lock()
	w.r.heldOn = "acme"
	w.r.mu.Unlock()
	for minute := 11; minute <= 20; minute++ {
		if w.tick(began.Add(time.Duration(minute) * time.Minute)) {
			t.Fatalf("watchdog stopped turn waiting on user after %d minutes", minute)
		}
	}
	w.r.mu.Lock()
	w.r.heldOn = ""
	w.r.mu.Unlock()
	// A full day of system sleep counts as one poll plus one second.
	if w.tick(began.Add(24*time.Hour)) || w.idle != time.Minute+time.Second {
		t.Fatalf("idle after sleep = %s, want %s", w.idle, time.Minute+time.Second)
	}
	if ctx.Err() != nil {
		t.Error("watchdog stopped turn that had not reached the idle limit")
	}
}
