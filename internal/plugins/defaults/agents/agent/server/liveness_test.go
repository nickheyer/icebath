package server

import (
	"context"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/hooks"
)

// livenessTurn makes the rig's run look as if a root turn of it runs under a lease, and returns a watchdog of that turn with the limit
// whose clock started at the time given, the context the turn runs in and its lease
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

// A turn that makes no progress for the limit is stopped by the liveness watchdog for hooks.StopStalled, and its lease is renewed no more,
// while a look that finds progress since the last one starts the count again
func TestTheWatchdogStopsATurnWithoutProgress(t *testing.T) {
	began := time.Unix(1000, 0)
	w, ctx, lease := livenessTurn(t, 3*time.Minute, began)
	if w.tick(began.Add(time.Minute)) || w.tick(began.Add(2*time.Minute)) {
		t.Fatal("the watchdog stopped a turn before the limit")
	}
	w.r.progress.stamp()
	if w.tick(began.Add(3*time.Minute)) || w.idle != 0 {
		t.Fatalf("a look after progress counts %s without progress", w.idle)
	}
	for minute := 4; minute < 6; minute++ {
		if w.tick(began.Add(time.Duration(minute) * time.Minute)) {
			t.Fatalf("the watchdog stopped a turn %d minutes after its last progress, before the limit", minute-3)
		}
	}
	if !w.tick(began.Add(6 * time.Minute)) {
		t.Fatalf("the watchdog let a turn go on after %s without progress", w.idle)
	}
	if ctx.Err() == nil {
		t.Error("the stopped turn still runs")
	}
	w.r.mu.Lock()
	halt := w.r.halt
	w.r.mu.Unlock()
	if halt != hooks.StopStalled {
		t.Errorf("the turn was stopped for %q, want %q", halt, hooks.StopStalled)
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.active {
		t.Error("the lease of the stopped turn is still renewed")
	}
}

// A model request or a tool call that runs counts as progress for as long as it runs, and so does a wait on the user, and time this
// computer slept never counts: each look counts at most one poll and a second
func TestTheWatchdogWaitsForWorkThatRunsAndForTheUser(t *testing.T) {
	began := time.Unix(1000, 0)
	w, ctx, _ := livenessTurn(t, 3*time.Minute, began)
	running := w.r.progress.begin()
	for minute := 1; minute <= 10; minute++ {
		if w.tick(began.Add(time.Duration(minute) * time.Minute)) {
			t.Fatalf("the watchdog stopped a turn while its request ran, after %d minutes", minute)
		}
	}
	running()
	running()
	w.r.progress.mu.Lock()
	count := w.r.progress.running
	w.r.progress.mu.Unlock()
	if count != 0 {
		t.Fatalf("a request that ended counts %d running", count)
	}
	w.r.mu.Lock()
	w.r.heldOn = "acme"
	w.r.mu.Unlock()
	for minute := 11; minute <= 20; minute++ {
		if w.tick(began.Add(time.Duration(minute) * time.Minute)) {
			t.Fatalf("the watchdog stopped a turn that waits on its user, after %d minutes", minute)
		}
	}
	w.r.mu.Lock()
	w.r.heldOn = ""
	w.r.mu.Unlock()
	// A day asleep counts as one poll and a second
	if w.tick(began.Add(24*time.Hour)) || w.idle != time.Minute+time.Second {
		t.Fatalf("a look after a day asleep counts %s without progress", w.idle)
	}
	if ctx.Err() != nil {
		t.Error("the watchdog stopped a turn that never went the limit without progress")
	}
}
