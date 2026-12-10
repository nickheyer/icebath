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

	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// leastLivenessPoll is the shortest time between two looks of the liveness watchdog, however short the settings or the limit make it
	leastLivenessPoll = 10 * time.Millisecond
	// livenessGoroutines caps the goroutines whose stacks the log is given when the watchdog stops a turn, the turn's own first
	livenessGoroutines = 40
	// livenessStacks caps the buffer the stacks of every goroutine are read into
	livenessStacks = 64 << 20
	// turnMark follows the first line of the stack of the goroutine the stopped turn runs on
	turnMark = " <- turn goroutine"
)

// What the windows of a turn the liveness watchdog stopped are told, with how long the turn went without progress
const stalledNote = "⚠ This turn made no progress for %s, so icebath stopped it and let go of the conversation's lease, so the " +
	"conversation can go on. Send your message again to retry."

// progress is the clock of the progress of a run's turns, which the liveness watchdog of a root turn reads: when a turn last made
// progress, how often it did, and how many model requests and tool calls of the run run now, each of which counts as progress while it
// runs, as upstream's heartbeats of a request in flight and of a running tool do.
type progress struct {
	mu      sync.Mutex
	at      time.Time
	moves   uint64
	running int
}

// stamp records progress now, such as an event of the model's stream.
func (p *progress) stamp() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.at, p.moves = time.Now(), p.moves+1
}

// begin counts a model request or a tool call as running until the function it returns is called, each end a progress of its own.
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

// watchdog stops a root turn that makes no progress for as long as the settings of its session allow: no model request or tool call
// runs, nothing stamped progress, no summary of the conversation runs, and the session does not wait on its user for an answer or an
// approval. Time this computer slept never counts. A stopped turn is stopped for hooks.StopStalled, its windows are told why, the log is
// given the stacks of the goroutines with the turn's own marked first, and its lease is renewed no more, so a turn that can't unwind lets
// the conversation go once the lease expires.
type watchdog struct {
	a     *Agent
	r     *run
	lease *turnLease
	limit time.Duration
	clock awake
	// How long the turn went without progress, and the count of progress it last saw
	idle time.Duration
	seen uint64
	// Goroutine the turn runs on, whose stack the dump marks. 0 when not known
	turn uint64
}

// watchTurn starts the liveness watchdog of a root turn of the run, in the background where Close waits for it, and returns the function
// that ends it once the turn is over. It is called on the goroutine the turn runs on, which the stack dump of a stopped turn marks. A
// subagent's turn, which its own idle watch covers, and a limit of zero in the session's settings watch nothing. The watchdog looks as
// often as the settings say, and four times over a limit shorter than four of those looks.
func (a *Agent) watchTurn(r *run, lease *turnLease, root bool) func() {
	settings := a.settings(r)
	limit := settings.GetDuration(agentconfig.TurnLiveness)
	if !root || limit <= 0 {
		return func() {}
	}
	poll := max(min(settings.GetDuration(agentconfig.TurnLivenessPoll), limit/4), leastLivenessPoll)
	w := &watchdog{a: a, r: r, lease: lease, limit: limit, clock: newAwake(poll), turn: goroutineID()}
	// The clock starts with the turn, so the time since an earlier turn of the run never counts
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
	return sync.OnceFunc(func() { close(done) })
}

// tick looks at the progress of the turn once, at now, and reports whether it stopped the turn. The decision and the stop are one step
// under the lock of the clock, so a request or a tool call that starts as the turn is stopped starts after the stop, and progress that
// landed since the last look is never stopped.
func (w *watchdog) tick(now time.Time) bool {
	ran := w.clock.look(now)
	r := w.r
	waiting := w.waits()
	r.progress.mu.Lock()
	if waiting || r.progress.running > 0 || r.progress.moves != w.seen {
		w.seen, w.idle = r.progress.moves, 0
		r.progress.mu.Unlock()
		return false
	}
	if w.idle += ran; w.idle < w.limit {
		r.progress.mu.Unlock()
		return false
	}
	idle := w.idle
	r.mu.Lock()
	doing := r.doing
	w.a.notify(r, fmt.Sprintf(stalledNote, strs.About(idle)))
	r.halts(hooks.StopStalled)
	r.mu.Unlock()
	w.lease.abandon()
	r.progress.mu.Unlock()
	// The stacks are read and logged once the stop is made, so no request or tool call waits on the clock while they are
	log.Error().Str("session", r.sessionID()).Dur("idle", idle).Str("last", doing).Str("stacks", stacksOf(w.turn)).
		Msg("The liveness watchdog stopped a turn that made no progress and stopped renewing its lease")
	return true
}

// goroutineID returns the id of the goroutine it runs on, read from the first line of its stack, 0 when that line can't be read
func goroutineID() uint64 {
	buf := make([]byte, 64)
	return stackID(buf[:runtime.Stack(buf, false)])
}

// stackID returns the id of the goroutine a stack is of, read from its first line, "goroutine 7 [running]:". 0 when the line names none
func stackID(stack []byte) uint64 {
	rest, ok := bytes.CutPrefix(stack, []byte("goroutine "))
	if !ok {
		return 0
	}
	field, _, _ := bytes.Cut(rest, []byte(" "))
	id, _ := strconv.ParseUint(string(field), 10, 64)
	return id
}

// stacksOf returns the stacks of the process's goroutines for the log, at most livenessGoroutines of them and how many more were left out.
// The stack of the turn's goroutine comes first, its first line marked, so no cap leaves out the call the turn sat in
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

// waits reports whether the turn waits on what is no stall: its user, for answers to its questions, a choice about an account that ran
// out or an approval, or a summary of the conversation, which its own watchdog covers.
func (w *watchdog) waits() bool {
	r := w.r
	r.mu.Lock()
	waiting := r.waitsOnUser() || r.cx.status != ""
	r.mu.Unlock()
	return waiting || w.a.approvals != nil && len(w.a.approvals.Pending(r.sessionID())) > 0
}
