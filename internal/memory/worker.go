package memory

import (
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// Bounds of the calls of an outside service, alpha's
const (
	// Longest Close waits for the work queued for the services before it lets the rest go
	drainBound = 5 * time.Second
	// A call in the background running longer than this counts as stuck
	stall = 30 * time.Second
	// New calls stop once this many calls started since the last that answered are overdue
	mostStuck = 4
	// While calls are stopped one goes through every so long, to see whether the service answers again
	probeEvery = time.Minute
	// Most calls in flight for one service of one profile, those left running past their bound among them
	mostInFlight = 16
)

// Service of a profile a gate admits calls of
type gateKey struct {
	profile, service string
}

// A call the gate admitted: when it started and when it is overdue
type gateCall struct {
	start, deadline time.Time
}

// Admission of one kind of call of the outside services, by profile and service: a service whose calls keep running past their bound is
// asked no more, but for one call every so often, until one answers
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

// Admits the call under the token, overdue past the bound, false when the gate is shut; with how many calls are stuck and how many the
// gate skipped in a row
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

// The call of the token ended, ok when it answered: a key with no call left is forgotten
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

// Calls of the profile's services that are stuck now, and those the gate skipped in a row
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

// States of a task of a worker
const (
	taskPending = iota
	taskRunning
	taskDone
	taskCancelled
)

// One task of a worker, and what it is: a write of what a session did, or a recall readied for the next turn
type task struct {
	run   func()
	kind  string
	state int
	over  chan struct{}
}

// Whether the task ran or was let go
func (t *task) ended() bool {
	select {
	case <-t.over:
		return true
	default:
		return false
	}
}

// Kinds of the tasks of a worker
const (
	writeTask    = "write"
	prefetchTask = "prefetch"
)

// One worker of a profile that runs its tasks one at a time in the order they came, so the service hears what a session did in order: it
// starts with the first task and ends once shut and its queue is empty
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

// Queues the task, false once the worker is shut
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

// Takes no more tasks; those queued still run
func (w *worker) shut() {
	w.mu.Lock()
	w.closed = true
	w.cond.Broadcast()
	w.mu.Unlock()
}

// Lets go of a task that has not started, false once it runs or ran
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

// Tasks queued or running
func (w *worker) tasks() []*task {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]*task, 0, len(w.live))
	for t := range w.live {
		out = append(out, t)
	}
	return out
}

// Runs the work, a panic of a service told rather than ending the worker
func recovered(work func()) {
	defer func() {
		if failure := recover(); failure != nil {
			log.Warn().Interface("panic", failure).Msg("a call of the memory service panicked")
		}
	}()
	work()
}

// How the last close of memory let go of the work queued for the services
type Drain struct {
	// drained, or timed out with work let go
	Status string
	// Writes and recalls that never ran, and tasks still running when the bound passed
	Writes, Prefetches, Running int
}
