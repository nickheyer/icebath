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

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Stop reasons when pre-approval preparation or a prepared batch times out.
const (
	stopPreparation  = "approval_batch_preparation_timeout"
	stopBatchTimeout = "approval_batch_timeout"
)

// Cancellation causes for pending pre-approval prompts.
var (
	errBatchEnded         = errors.New("the call did not run with this batch")
	errBatchFailed        = errors.New("an earlier call in the reply failed, so approval is asked again at execution time")
	errPreparationTimeout = errors.New("pre-approval preparation timed out before calls started")
	errBatchTimeout       = errors.New("a call in the batch timed out, so the remaining calls were skipped")
	errArgumentsChanged   = errors.New("call arguments changed after pre-approval, so approval is asked again at execution time")
)

// preparing runs advance approval checks across sequential preparable tool calls so prompts appear together while calls execute sequentially.
type preparing struct {
	x *executor
	// All calls in the batch and the subset with pre-approval preparations.
	run   []*pending
	calls []*preparation
	// Time spent waiting on user prompts, excluded from per-call preparation timeouts.
	waits *waiting
	mu    sync.Mutex
	// Unsubscribes from approval prompt updates when done.
	unobserve func()
	// Active preparation awaiting its initial prompt and all seen prompt IDs.
	current *preparation
	seen    map[string]bool
	// True once a prior call failed or was skipped, invalidating later pre-approvals.
	failed bool
}

// preparation tracks advance approval state for a single tool call.
type preparation struct {
	batch *preparing
	// Target tool call (peeled from single-call wrappers).
	p *pending
	// Raw JSON arguments used for pre-approval.
	raw string
	// ready closes once the prompt is published or decided, and done closes once decided.
	ready   chan struct{}
	readied sync.Once
	done    chan struct{}
	settled sync.Once
	// Decision populated before done closes.
	prepared tools.Prepared
	ok       bool
	// Cancels an unanswered prompt, populated once started.
	cancel context.CancelCauseFunc
}

// preparable returns the underlying tool call if it supports advance approval, or nil.
func preparable(p *pending) *pending {
	if one, ok := peeled(p); ok {
		p = one
	}
	if !p.known || p.invalid != "" || p.args == nil || p.bridged != nil || p.def.Prepare == nil {
		return nil
	}
	return p
}

// approvalRuns returns [start, end) slices of two or more consecutive preparable calls.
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

// prepare starts advance approval for eligible calls in run, returning nil if prompts cannot be answered or fewer than two calls qualify.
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
		// Exclude only user wait time incurred after this preparation starts.
		started := time.Now().Add(-b.waits.sofar())
		b.start(ctx, c)
		switch b.waits.await(c.ready, ctx.Done(), started, x.single) {
		case waitStopped:
			b.end(context.Cause(ctx))
			return b
		case waitExpired:
			log.Warn().Str("session", x.r.sessionID()).Str("tool", c.p.call.GetName()).Dur("limit", x.single).
				Msg("Pre-approval preparation timed out, so the reply stops")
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

// published unblocks the active preparation when a new approval prompt appears.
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

// start invokes def.Prepare asynchronously in a cloned environment with isolated wait tracking.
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
	// Count preparation prompts toward active turn progress.
	running := x.r.progress.begin()
	go func() {
		defer running()
		defer context.AfterFunc(callCtx, running)()
		prepared, ok := preparedSafely(callCtx, c.p.def, call)
		c.settle(prepared, ok)
	}()
}

// settle records the preparation result and unblocks waiters.
func (c *preparation) settle(prepared tools.Prepared, ok bool) {
	c.settled.Do(func() {
		c.prepared, c.ok = prepared, ok
		close(c.done)
		c.readied.Do(func() { close(c.ready) })
	})
}

// take waits for and returns the pre-approval decision, or nil if unavailable or the batch failed.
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

// takeFor returns the pre-approval decision if raw still matches the prepared arguments, cancelling any stale prompt otherwise.
func (c *preparation) takeFor(ctx context.Context, raw string) *tools.Prepared {
	if !sameArguments(raw, c.raw) {
		if c.cancel != nil {
			c.cancel(errArgumentsChanged)
		}
		return nil
	}
	return c.take(ctx)
}

// sofar returns total user wait time including any wait currently in progress.
func (w *waiting) sofar() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.quiet != nil {
		return w.spent + time.Since(w.since)
	}
	return w.spent
}

// broken reports whether any prior call in the batch failed or was skipped.
func (b *preparing) broken() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failed
}

// committed reconciles a finished call against the batch, invalidating later pre-approvals on failure or timeout.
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
			Msg("Pre-approved tool call timed out, so the reply stops")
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

// fail marks the batch as broken so later calls fall back to on-demand approval.
func (b *preparing) fail() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failed = true
}

// end unsubscribes and cancels any pending preparation prompts with cause.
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

// sameArguments reports whether two JSON argument strings represent equal values, preserving exact numbers.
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

// exactJSON decodes raw as a single JSON value with json.Number precision.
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
