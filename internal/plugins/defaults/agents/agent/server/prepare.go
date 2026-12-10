package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Why the reply is stopped when asking the approvals of a run ahead took longer than one call may, and when a call of a run whose approvals
// were asked ahead ran out of time, so no call approved after it starts while it may still run
const (
	stopPreparation  = "approval_batch_preparation_timeout"
	stopBatchTimeout = "approval_batch_timeout"
)

// Why a prompt of a run asked ahead that nobody answered yet is taken back, which what waited on it is told
var (
	errBatchEnded         = errors.New("the call it was asked for did not run with it")
	errBatchFailed        = errors.New("an earlier call of the reply failed, so the call is asked about again as it runs")
	errPreparationTimeout = errors.New("asking the approvals of the reply's calls ahead took too long, so none of them were started")
	errBatchTimeout       = errors.New("a call of the reply ran out of time, so the calls after it were not started")
	errArgumentsChanged   = errors.New("the call's arguments changed after its approval was asked, so it is asked about again as it runs")
)

// The advance approval pass over a run of adjacent calls of one reply whose tools decide their approval before they run (upstream
// terminal_approval_batch.py). Every approval of the run is asked ahead, one call after another as soon as the one before has its prompt out
// or its decision made, so the user sees the prompts together, while the calls still run one after another. A call takes its own decision
// as it runs, only while no result of the run before it failed or never ran and only for the arguments the decision was made on, and its
// tool checks the decision again against what really runs. Nothing runs and nothing is acquired while the approvals are asked
type preparing struct {
	x *executor
	// Every call of the run, and the preparations of those asked about ahead, in their order
	run   []*pending
	calls []*preparation
	// The time the preparations spent waiting on the user, which the limit of each start leaves out
	waits *waiting
	mu    sync.Mutex
	// Stops telling the pass of the session's prompts, nil once it was stopped
	unobserve func()
	// The preparation being started, whose prompt the next new prompt of the session is, and every prompt seen so far
	current *preparation
	seen    map[string]bool
	// A result of the run that failed or of a call that never ran was committed, so no later call takes a decision made ahead
	failed bool
}

// One call's approval asked ahead
type preparation struct {
	batch *preparing
	// The call its tool decides on: the call of the run, or for a tool_call of one tool the call of that tool
	p *pending
	// The arguments the decision is made on, as the model wrote them
	raw string
	// Closed once the call's prompt is out or its decision made, and once its decision is made
	ready   chan struct{}
	readied sync.Once
	done    chan struct{}
	settled sync.Once
	// The decision and whether one was made, set before done is closed
	prepared tools.Prepared
	ok       bool
	// Takes back the call's prompt nobody answered yet, waking what waits on it with the cause. nil before the preparation started
	cancel context.CancelCauseFunc
}

// The call whose approval its tool decides ahead: the call, or for a tool_call of one tool the call of that tool. nil for a call of a tool
// that decides nothing ahead, one the turn does not offer and one whose arguments are no JSON object
func preparable(p *pending) *pending {
	if one, ok := peeled(p); ok {
		p = one
	}
	if !p.known || p.invalid != "" || p.args == nil || p.bridged != nil || p.def.Prepare == nil {
		return nil
	}
	return p
}

// Where each run of two or more adjacent calls whose tools decide their approval ahead begins and ends among the calls
func approvalRuns(calls []*pending) [][2]int {
	var spans [][2]int
	for i := 0; i < len(calls); {
		j := i
		for j < len(calls) && preparable(calls[j]) != nil {
			j++
		}
		if j-i >= 2 {
			spans = append(spans, [2]int{i, j})
		}
		i = max(j, i+1)
	}
	return spans
}

// Starts the advance pass over a run of calls. nil, with nothing asked ahead, when nobody can answer a prompt of the turn, the reply was
// stopped, a call of the run has no id or shares it with another, or fewer than two calls of it are to be asked about: a call the guardrails
// would refuse now or whose arguments carry a compression marker is asked nothing ahead. Each call's approval is asked in its turn, the next
// once its prompt is out or its decision made. A start past the single call limit, the time on the user left out, ends the pass and stops
// the reply, so its calls are skipped
func (x *executor) prepare(ctx context.Context, run []*pending) *preparing {
	if ctx.Err() != nil || x.a.approvals == nil || x.asking.Config == nil || !x.a.approvals.Answerable(x.asking) {
		return nil
	}
	b := &preparing{x: x, run: run, waits: &waiting{}, seen: map[string]bool{}}
	ids := map[string]bool{}
	var owners []*pending
	for _, p := range run {
		id := p.call.GetId()
		if id == "" || ids[id] {
			return nil
		}
		ids[id] = true
		one := preparable(p)
		if one == nil || prunedArguments(one.def, one.args) != nil || x.guard.refuses(one.call.GetName(), one.args) {
			continue
		}
		b.calls = append(b.calls, &preparation{batch: b, p: one, raw: one.call.GetArguments(), ready: make(chan struct{}),
			done: make(chan struct{})})
		owners = append(owners, p)
	}
	if len(b.calls) < 2 {
		return nil
	}
	for i, p := range owners {
		p.preparation = b.calls[i]
	}
	session := x.asking.Session
	b.unobserve = x.a.approvals.Observe(func(id string, prompts []approvals.Prompt) {
		if id == session {
			b.published(prompts)
		}
	})
	b.published(x.a.approvals.Pending(session))
	for _, c := range b.calls {
		b.mu.Lock()
		b.current = c
		b.mu.Unlock()
		// Only the time the user is waited on from this start on is left out of its limit, never what they were waited on before it
		started := time.Now().Add(-b.waits.sofar())
		b.start(ctx, c)
		switch b.waits.await(c.ready, ctx.Done(), started, x.single) {
		case waitStopped:
			b.end(context.Cause(ctx))
			return b
		case waitExpired:
			log.Warn().Str("session", x.r.sessionID()).Str("tool", c.p.call.GetName()).Dur("limit", x.single).
				Msg("Asking the approvals of the reply's calls ahead took too long, so the reply was stopped")
			b.end(errPreparationTimeout)
			x.halt(stopPreparation)
			return b
		}
	}
	b.mu.Lock()
	b.current = nil
	unobserve := b.unobserve
	b.unobserve = nil
	b.mu.Unlock()
	if unobserve != nil {
		unobserve()
	}
	return b
}

// Takes in the prompts waiting in the session: a prompt not seen before is the one of the preparation being started, which may then let
// the next one start
func (b *preparing) published(prompts []approvals.Prompt) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, prompt := range prompts {
		if b.seen[prompt.ID] {
			continue
		}
		b.seen[prompt.ID] = true
		if c := b.current; c != nil {
			c.readied.Do(func() { close(c.ready) })
		}
	}
}

// Starts asking the call's approval on a goroutine of its own: its tool is handed a call of its own with a copy of the arguments and of the
// turn's environment, whose questions to the user count as waiting on them and name the call to the hooks that hear of them. A stop of the
// reply or the end of the pass takes its prompt back at once
func (b *preparing) start(ctx context.Context, c *preparation) {
	x := b.x
	callCtx, cancel := context.WithCancelCause(hooks.WithCall(ctx, c.p.call.GetId()))
	c.cancel = cancel
	env := *x.env
	b.waits.asks(&env, nil)
	var copied map[string]any
	if json.Unmarshal([]byte(cmp.Or(c.raw, "{}")), &copied) != nil {
		copied = nil
	}
	call := &tools.Call{Name: c.p.call.GetName(), Args: copied, RawArgs: c.raw, ToolCallID: c.p.call.GetId(), SessionID: x.r.sessionID(),
		Env: &env}
	// The call counts as progress of the turn while its approval is asked, as a call that waits on an approval as it runs does
	running := x.r.progress.begin()
	go func() {
		defer running()
		defer context.AfterFunc(callCtx, running)()
		prepared, ok := c.p.def.Prepare(callCtx, call)
		c.settle(prepared, ok)
	}()
}

// Keeps the decision made for the call, once, which ends its turn in the pass
func (c *preparation) settle(prepared tools.Prepared, ok bool) {
	c.settled.Do(func() {
		c.prepared, c.ok = prepared, ok
		close(c.done)
		c.readied.Do(func() { close(c.ready) })
	})
}

// The decision made ahead for the call once it is made: nil when none was, a result of the run before it failed or never ran, or the call
// was stopped first
func (c *preparation) take(ctx context.Context) *tools.Prepared {
	select {
	case <-c.done:
	case <-ctx.Done():
		return nil
	}
	if !c.ok || c.batch.broken() {
		return nil
	}
	prepared := c.prepared
	return &prepared
}

// The decision made ahead for the call as take gives it, for the arguments the call runs with as the hooks and wrappers left them. A call
// whose arguments are no longer those the decision was made on takes none, and its prompt nobody answered yet is taken back at once, so the
// user answers only what will run
func (c *preparation) takeFor(ctx context.Context, raw string) *tools.Prepared {
	if !sameArguments(raw, c.raw) {
		if c.cancel != nil {
			c.cancel(errArgumentsChanged)
		}
		return nil
	}
	return c.take(ctx)
}

// Time the user was waited on in the pass so far, a wait still open counted up to now
func (w *waiting) sofar() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.quiet != nil {
		return w.spent + time.Since(w.since)
	}
	return w.spent
}

// Whether a result of the run failed or was of a call that never ran
func (b *preparing) broken() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failed
}

// Takes in the result of a call of the reply as it was committed. For a call of the run, its prompt still waiting is taken back, its call
// being done with it. A call of the run that ran out of time ends the pass and stops the reply, so no call approved ahead starts while it may
// still run. A result that failed or of a call that never ran keeps every later call of the run from a decision made ahead and takes back
// their prompts still waiting, so each is asked as it runs. The pass ends after the run's last call
func (b *preparing) committed(p *pending, result ran) {
	if b == nil {
		return
	}
	at := slices.Index(b.run, p)
	if at < 0 {
		return
	}
	if c := p.preparation; c != nil && c.batch == b && c.cancel != nil {
		c.cancel(errBatchEnded)
	}
	if result.abandoned && result.effect == "unknown" {
		log.Warn().Str("session", b.x.r.sessionID()).Str("tool", p.call.GetName()).
			Msg("A call whose approval was asked ahead with others ran out of time, so the reply was stopped")
		b.fail()
		b.end(errBatchTimeout)
		b.x.halt(stopBatchTimeout)
		return
	}
	if result.failed || result.effect == "none" {
		b.fail()
		for _, c := range b.calls {
			if c.cancel != nil {
				c.cancel(errBatchFailed)
			}
		}
	}
	if at == len(b.run)-1 {
		b.end(errBatchEnded)
	}
}

// Keeps every later call of the run from a decision made ahead
func (b *preparing) fail() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failed = true
}

// Ends the pass: stops telling it of the session's prompts, takes back every prompt of its calls nobody answered yet with the cause, and
// settles a call never started as decided nothing. Ending it again does nothing more
func (b *preparing) end(cause error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	unobserve := b.unobserve
	b.unobserve, b.current = nil, nil
	b.mu.Unlock()
	if unobserve != nil {
		unobserve()
	}
	for _, c := range b.calls {
		if c.cancel != nil {
			c.cancel(cause)
		} else {
			c.settle(tools.Prepared{}, false)
		}
	}
}

// Whether two calls' arguments are the same JSON, however they are spaced or their keys ordered, every number as it is written
func sameArguments(a, b string) bool {
	if a == b {
		return true
	}
	left, ok := exactJSON(cmp.Or(a, "{}"))
	if !ok {
		return false
	}
	right, ok := exactJSON(cmp.Or(b, "{}"))
	return ok && reflect.DeepEqual(left, right)
}

// Text read as one JSON value with each number kept as written, so two that differ past what a float holds are told apart. false for text
// that is no JSON value or holds more after it
func exactJSON(raw string) (any, bool) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return nil, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return value, true
}
