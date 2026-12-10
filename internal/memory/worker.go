package memory

import (
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// Operational limits for external memory service calls and shutdown draining.
const (
	// drainBound is the maximum time Close waits for queued service tasks before dropping remaining work.
	drainBound = 5 * time.Second
	// stall is the duration after which a background service call is considered stuck.
	stall = 30 * time.Second
	// mostStuck is the number of overdue calls that triggers the circuit breaker.
	mostStuck = 4
	// probeEvery is the interval between probe calls allowed through while the circuit breaker is open.
	probeEvery = time.Minute
	// mostInFlight caps concurrent in-flight calls (including timed-out calls) per profile and service.
	mostInFlight = 16
)

// gateKey identifies a per-profile, per-service circuit breaker bucket.
type gateKey struct {
	profile, service string
}

// gateCall tracks the start time and deadline of an admitted call.
type gateCall struct {
	start, deadline time.Time
}

// gate implements a per-profile, per-service circuit breaker for overdue external memory calls.
type gate struct {
	mu      sync.Mutex
	calls   map[gateKey]map[uint64]gateCall
	lastOK  map[gateKey]time.Time
	probeAt map[gateKey]time.Time
	skipped map[gateKey]int
}

func newGate() *gate {
	return &gate{calls: map[gateKey]map[uint64]gateCall{}, lastOK: map[gateKey]time.Time{}, probeAt: map[gateKey]time.Time{},
		skipped: map[gateKey]int{}}
}

// enter attempts to admit a call under token with timeout bound.
// Returns (admitted, stuckCount, consecutiveSkippedCount).
func (g *gate) enter(key gateKey, token uint64, bound time.Duration) (bool, int, int) {
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	calls := g.calls[key]
	if calls == nil {
		calls = map[uint64]gateCall{}
		g.calls[key] = calls
	}
	lastOK, answered := g.lastOK[key]
	stuck := 0
	for _, call := range calls {
		if (!answered || call.start.After(lastOK)) && now.After(call.deadline) {
			stuck++
		}
	}
	admit := false
	switch {
	case len(calls) >= mostInFlight:
	case stuck < mostStuck:
		admit = true
		delete(g.probeAt, key)
		delete(g.skipped, key)
	default:
		at, ok := g.probeAt[key]
		if !ok {
			at = now
			g.probeAt[key] = now
		}
		if admit = now.Sub(at) >= probeEvery; admit {
			g.probeAt[key] = now
		}
	}
	if !admit {
		g.skipped[key]++
		return false, stuck, g.skipped[key]
	}
	calls[token] = gateCall{start: now, deadline: now.Add(bound)}
	return true, stuck, 0
}

// leave marks the call for token complete, updating lastOK if ok is true and cleaning up empty buckets.
func (g *gate) leave(key gateKey, token uint64, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	calls := g.calls[key]
	if _, found := calls[token]; !found {
		return
	}
	delete(calls, token)
	if len(calls) > 0 {
		if ok {
			g.lastOK[key] = time.Now()
		}
		return
	}
	delete(g.calls, key)
	delete(g.lastOK, key)
	delete(g.probeAt, key)
	delete(g.skipped, key)
}

// standing returns total stuck calls and skipped-call counts across all services for profile.
func (g *gate) standing(profile string) (stuck, skipped int) {
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, calls := range g.calls {
		if key.profile != profile {
			continue
		}
		lastOK, answered := g.lastOK[key]
		for _, call := range calls {
			if (!answered || call.start.After(lastOK)) && now.After(call.deadline) {
				stuck++
			}
		}
		skipped += g.skipped[key]
	}
	return stuck, skipped
}

// Worker task lifecycle states.
const (
	taskPending = iota
	taskRunning
	taskDone
	taskCancelled
)

// task represents a queued write or background prefetch operation on a profile worker.
type task struct {
	run   func()
	kind  string
	state int
	over  chan struct{}
}

// ended reports whether the task has finished or been cancelled.
func (t *task) ended() bool {
	select {
	case <-t.over:
		return true
	default:
		return false
	}
}

// Worker task kinds.
const (
	writeTask    = "write"
	prefetchTask = "prefetch"
)

// worker executes queued tasks sequentially for a single profile, starting on first submission and exiting once shut and drained.
type worker struct {
	mu      sync.Mutex
	cond    *sync.Cond
	queue   []*task
	live    map[*task]bool
	closed  bool
	running bool
}

func newWorker() *worker {
	w := &worker{live: map[*task]bool{}}
	w.cond = sync.NewCond(&w.mu)
	return w
}

// submit enqueues a task, returning false if the worker is closed.
func (w *worker) submit(run func(), kind string) (*task, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, false
	}
	t := &task{run: run, kind: kind, over: make(chan struct{})}
	w.queue = append(w.queue, t)
	w.live[t] = true
	if !w.running {
		w.running = true
		go w.work()
	}
	w.cond.Signal()
	return t, true
}

func (w *worker) work() {
	for {
		w.mu.Lock()
		for len(w.queue) == 0 && !w.closed {
			w.cond.Wait()
		}
		if len(w.queue) == 0 {
			w.running = false
			w.mu.Unlock()
			return
		}
		t := w.queue[0]
		w.queue = w.queue[1:]
		if t.state == taskCancelled {
			w.mu.Unlock()
			continue
		}
		t.state = taskRunning
		w.mu.Unlock()
		recovered(t.run)
		w.mu.Lock()
		t.state = taskDone
		delete(w.live, t)
		w.mu.Unlock()
		close(t.over)
	}
}

// shut marks the worker closed so no new tasks are accepted while queued tasks drain.
func (w *worker) shut() {
	w.mu.Lock()
	w.closed = true
	w.cond.Broadcast()
	w.mu.Unlock()
}

// cancel cancels a pending task before it starts, returning false if already running or done.
func (w *worker) cancel(t *task) bool {
	w.mu.Lock()
	if t.state != taskPending {
		w.mu.Unlock()
		return t.state == taskCancelled
	}
	t.state = taskCancelled
	delete(w.live, t)
	w.mu.Unlock()
	close(t.over)
	return true
}

// tasks returns all currently pending or running tasks.
func (w *worker) tasks() []*task {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]*task, 0, len(w.live))
	for t := range w.live {
		out = append(out, t)
	}
	return out
}

// recovered executes work and logs any panic instead of crashing the worker goroutine.
func recovered(work func()) {
	defer func() {
		if failure := recover(); failure != nil {
			log.Warn().Interface("panic", failure).Msg("memory service call panicked")
		}
	}()
	work()
}

// Drain reports the outcome of draining profile workers during Memory.Close.
type Drain struct {
	// Status is "drained" or "timed out".
	Status string
	// Counts of dropped writes, dropped prefetches, and tasks still running after drainBound.
	Writes, Prefetches, Running int
}
