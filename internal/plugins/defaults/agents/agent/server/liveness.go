package server

import (
	"bytes"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// leastLivenessPoll is the minimum polling interval for the liveness watchdog.
	leastLivenessPoll = 10 * time.Millisecond
	// livenessGoroutines caps the number of goroutines included in stall stack dumps.
	livenessGoroutines = 40
	// livenessStacks caps the buffer size for capturing all goroutine stacks.
	livenessStacks = 64 << 20
	// turnMark marks the stalled turn goroutine in stack dumps.
	turnMark = " <- turn goroutine"
)

// stalledNote is sent to session watchers when the liveness watchdog cancels a stalled turn.
const stalledNote = "This turn made no progress for %s, so icebath stopped it and released the conversation lease so the " +
	"conversation can continue. Send your message again to retry."

// progress tracks turn activity timestamps, event counts, and active requests or tool calls for the liveness watchdog.
type progress struct {
	mu      sync.Mutex
	at      time.Time
	moves   uint64
	running int
	// The idle time the watchdog counted at countedAt for the counter value countedMoves, read by a chat waiting behind the reply
	// (stalled.go).
	counted      bool
	idle         time.Duration
	countedMoves uint64
	countedAt    time.Time
}

// stamp records a progress event such as a stream chunk.
func (p *progress) stamp() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.at, p.moves = time.Now(), p.moves+1
}

// begin marks an active request or tool call until the returned callback is invoked.
func (p *progress) begin() func() {
	p.mu.Lock()
	p.at, p.moves, p.running = time.Now(), p.moves+1, p.running+1
	p.mu.Unlock()
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.at, p.moves, p.running = time.Now(), p.moves+1, p.running-1
	})
}

// watchdog cancels a root turn when no progress, active work, or user wait occurs within the configured limit (excluding system sleep).
type watchdog struct {
	a     *Agent
	r     *run
	lease *turnLease
	limit time.Duration
	clock awake
	// Accumulated idle duration and last observed progress counter.
	idle time.Duration
	seen uint64
	// Turn goroutine ID, or 0 if unknown.
	turn uint64
	// When the turn began: a stalled turn takes the background commands started since then with it.
	began time.Time
}

// watchTurn starts a background liveness watchdog for a root turn and returns a stop function.
func (a *Agent) watchTurn(r *run, lease *turnLease, root bool) func() {
	settings := a.settings(r)
	limit := settings.GetDuration(agentconfig.TurnLiveness)
	if !root || limit <= 0 {
		return func() {}
	}
	poll := max(min(settings.GetDuration(agentconfig.TurnLivenessPoll), limit/4), leastLivenessPoll)
	w := &watchdog{a: a, r: r, lease: lease, limit: limit, clock: newAwake(poll), turn: goroutineID(), began: time.Now()}
	// Reset progress timestamp at turn start so prior turn idle time is not counted.
	r.progress.stamp()
	r.progress.mu.Lock()
	w.seen = r.progress.moves
	r.progress.mu.Unlock()
	done := make(chan struct{})
	a.aside(func() {
		tick := time.NewTicker(poll)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-a.ctx.Done():
				return
			case now := <-tick.C:
				if w.tick(now) {
					return
				}
			}
		}
	})
	return sync.OnceFunc(func() {
		close(done)
		r.progress.mu.Lock()
		r.progress.uncount()
		r.progress.mu.Unlock()
	})
}

// tick checks progress at now and cancels the turn if idle time exceeds the limit.
func (w *watchdog) tick(now time.Time) bool {
	ran := w.clock.look(now)
	r := w.r
	waiting := w.waits()
	r.progress.mu.Lock()
	if waiting || r.progress.running > 0 || r.progress.moves != w.seen {
		w.seen, w.idle = r.progress.moves, 0
		r.progress.count(0, w.seen, now)
		r.progress.mu.Unlock()
		return false
	}
	w.idle += ran
	r.progress.count(w.idle, w.seen, now)
	if w.idle < w.limit {
		r.progress.mu.Unlock()
		return false
	}
	idle := w.idle
	r.mu.Lock()
	doing := r.doing
	w.a.warned(r, fmt.Sprintf(stalledNote, strs.About(idle)))
	r.halts(hooks.StopStalled)
	stopped := time.Now()
	r.mu.Unlock()
	w.lease.abandon()
	r.progress.mu.Unlock()
	// The background commands the stalled turn started go with it, and those of the reply that follows are its own.
	w.reap(stopped)
	// Capture stacks after halting so in-flight work is not delayed.
	log.Error().Str("session", r.sessionID()).Dur("idle", idle).Str("last", doing).Str("stacks", stacksOf(w.turn)).
		Msg("Liveness watchdog stopped stalled turn and stopped renewing lease")
	return true
}

// reap stops the background commands the stalled turn started between its start and stopped, when it was halted. A command left
// running would report into a session whose reply was given up and start the work again. The commands of the turn's subagents end
// with their own sessions, and nothing another session started is touched. The kill waits for each process tree, so it runs off the
// watchdog's goroutine.
func (w *watchdog) reap(stopped time.Time) {
	a, r := w.a, w.r
	if a.terminal == nil || a.terminal.Jobs == nil {
		return
	}
	jobs, settings, session, began := a.terminal.Jobs, a.settings(r), r.sessionID(), w.began
	a.aside(func() {
		if killed := jobs.KillSince(a.ctx, settings, session, began, stopped, terminal.TurnStalled); killed > 0 {
			log.Warn().Str("session", session).Int("commands", killed).Msg("Stopped the background commands a stalled reply started")
		}
	})
}

// goroutineID returns the current goroutine ID, or 0 if unavailable.
func goroutineID() uint64 {
	buf := make([]byte, 64)
	return stackID(buf[:runtime.Stack(buf, false)])
}

// stackID parses the goroutine ID from the first line of a stack trace, or 0.
func stackID(stack []byte) uint64 {
	rest, ok := bytes.CutPrefix(stack, []byte("goroutine "))
	if !ok {
		return 0
	}
	field, _, _ := bytes.Cut(rest, []byte(" "))
	id, _ := strconv.ParseUint(string(field), 10, 64)
	return id
}

// stacksOf captures goroutine stacks for logging, placing the turn goroutine first and capping output at livenessGoroutines.
func stacksOf(turn uint64) string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) || len(buf) >= livenessStacks {
			buf = buf[:n]
			break
		}
		buf = make([]byte, min(2*len(buf), livenessStacks))
	}
	var stacks []string
	for _, stack := range strings.Split(strings.TrimSpace(string(buf)), "\n\n") {
		if turn == 0 || stackID([]byte(stack)) != turn {
			stacks = append(stacks, stack)
			continue
		}
		head, body, _ := strings.Cut(stack, "\n")
		stacks = append([]string{head + turnMark + "\n" + body}, stacks...)
	}
	if left := len(stacks) - livenessGoroutines; left > 0 {
		stacks = append(stacks[:livenessGoroutines], fmt.Sprintf("<%s omitted>", strs.Count(left, "more goroutine")))
	}
	return strings.Join(stacks, "\n\n")
}

// waits reports whether the turn is blocked on user input, approvals, or compaction rather than stalled.
func (w *watchdog) waits() bool {
	r := w.r
	r.mu.Lock()
	waiting := r.waitsOnUser() || r.cx.status != ""
	r.mu.Unlock()
	return waiting || w.a.approvals != nil && len(w.a.approvals.Pending(r.sessionID())) > 0
}
