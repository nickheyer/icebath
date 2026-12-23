package memory

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Author identifies the sender of a turn as reported by a chat integration.
type Author struct {
	ID, Name string
	Bot      bool
}

// Turn describes the start of a session turn: 1-based number, message text, author, responding model, and prior user message.
type Turn struct {
	Number   int
	Message  string
	Author   Author
	Model    string
	Previous string
}

// Ask carries the user's message and the query used to search memory (rewritten by an auxiliary model, or the message itself).
type Ask struct {
	Message, Query string
}

// Delegation describes a completed subagent task, its result, and its child session ID.
type Delegation struct {
	Task, Result, Child string
}

// Starter is implemented by memory services that observe turn-start events with author metadata.
type Starter interface {
	Started(ctx context.Context, session string, turn Turn) error
}

// Queuer is implemented by memory services that prefetch recall in the background after a turn for the next turn.
type Queuer interface {
	Queue(ctx context.Context, session string, ask Ask) error
}

// Delegator is implemented by memory services that record subagent outcomes.
// Subagents do not perform memory recall or sync during their own turns.
type Delegator interface {
	Delegated(ctx context.Context, session string, delegation Delegation) error
}

// Told records telemetry for a single memory service lifecycle call.
type Told struct {
	// Call is one of Calls (turn, rewrite, recall, sync, queue, checkpoint, compacted, ended, wrote, delegated).
	Call string
	// Outcome is "ok", "failed", "late" (exceeded timeout), or "skipped" (circuit-breaker open).
	Outcome string
	Took    time.Duration
}

// Calls lists the lifecycle call names reported via Telling.
var Calls = []string{"turn", "rewrite", "recall", "sync", "queue", "checkpoint", "compacted", "ended", "wrote", "delegated"}

// Telling registers a callback invoked after each memory service lifecycle call.
func (m *Memory) Telling(tell func(Told)) {
	m.telling.Store(&tell)
}

// tell emits a Told telemetry event if a callback is registered.
func (m *Memory) tell(call, outcome string, began time.Time) {
	if tell := m.telling.Load(); tell != nil {
		(*tell)(Told{Call: call, Outcome: outcome, Took: time.Since(began)})
	}
}

// trivial matches bare greetings, acknowledgments, and go-aheads that do not merit a memory search.
var trivial = lazyRegexp(`(?i)^(yes|no|ok|okay|sure|thanks|thank you|y|n|yep|nope|yeah|nah|hi|hey|hello|yo|sup|continue|go ahead|` +
	`do it|proceed|got it|cool|nice|great|done|next|lgtm|k)[\s!?.:;,"'~\x{2018}\x{2019}\x{201c}\x{201d}\x{2014}\x{2013}\x{2026}()\[\]{}<>*&^%$#@+=` +
	"`" + `\x{a0}]*$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Trivial reports whether message is blank, a slash command, or a bare greeting/acknowledgment that skips recall and rewriting.
func Trivial(message string) bool {
	text := strings.TrimSpace(message)
	return text == "" || strings.HasPrefix(text, "/") || trivial().MatchString(text)
}

// masked redacts secrets before sending text to an external memory service.
func masked(text string) string {
	return redact.File(text, false)
}

// serving returns the active Service and its kind name for cfg's profile, or false if none is active.
func (m *Memory) serving(cfg *config.Config) (Service, string, bool) {
	service, ok := m.Service(cfg)
	if !ok {
		return nil, "", false
	}
	kind, _ := m.Uses(cfg)
	return service, kind.Name, true
}

// limit returns the configured recall timeout for cfg's profile.
func (m *Memory) limit(cfg *config.Config) time.Duration {
	if bound := m.Own(cfg).GetDuration(memoryconfig.RecallTimeout); bound > 0 {
		return bound
	}
	return memoryconfig.DefaultRecallTimeout
}

// answered holds the result of an asynchronous bounded service call.
type answered struct {
	text string
	err  error
}

// bounded executes a foreground service call with a timeout and circuit-breaker gate.
// Calls that time out continue running in the background with their result discarded and count toward the gate limit.
func (m *Memory) bounded(ctx context.Context, cfg *config.Config, service, call string, run func(ctx context.Context) (string, error)) (string,
	bool, error) {
	began := time.Now()
	key, token, bound := gateKey{profile: cfg.Profile(), service: service}, m.tokens.Add(1), m.limit(cfg)
	if admitted, stuck, skipped := m.recalls.enter(key, token, bound); !admitted {
		if skipped == 1 || skipped%100 == 0 {
			log.Warn().Str("service", service).Str("profile", key.profile).Msgf("Memory service has %d calls past the timeout; skipping requests until a probe succeeds (%d skipped)", stuck, skipped)
		}
		m.tell(call, "skipped", began)
		return "", false, nil
	}
	answer := make(chan answered, 1)
	go func() {
		var got answered
		recovered(func() { got.text, got.err = run(context.WithoutCancel(ctx)) })
		m.recalls.leave(key, token, got.err == nil)
		answer <- got
	}()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case got := <-answer:
		outcome := "ok"
		if got.err != nil {
			outcome = "failed"
		}
		m.tell(call, outcome, began)
		return got.text, true, got.err
	case <-timer.C:
		log.Warn().Str("service", service).Str("profile", key.profile).Msgf("Memory service took longer than %s for %s; continuing without it and discarding the result", bound, call)
		m.tell(call, "late", began)
		return "", false, nil
	case <-ctx.Done():
		return "", false, ctx.Err()
	}
}

// gated runs a background service call unless the circuit breaker is open due to stalled calls.
func (m *Memory) gated(cfg *config.Config, service, call string, run func() error) {
	began := time.Now()
	key, token := gateKey{profile: cfg.Profile(), service: service}, m.tokens.Add(1)
	if admitted, stuck, skipped := m.calls.enter(key, token, stall); !admitted {
		if skipped == 1 || skipped%100 == 0 {
			log.Warn().Str("service", service).Str("profile", key.profile).Msgf("Memory service has %d calls stuck over %s; skipping session events until it responds (%d skipped)", stuck, stall, skipped)
		}
		m.tell(call, "skipped", began)
		return
	}
	var err error
	recovered(func() { err = run() })
	m.calls.leave(key, token, err == nil)
	if err != nil {
		log.Debug().Str("service", service).Err(err).Msg("memory service " + call + " failed")
		m.tell(call, "failed", began)
		return
	}
	m.tell(call, "ok", began)
}

// later enqueues work onto cfg's per-profile serial worker, returning false if Memory is shutting down.
func (m *Memory) later(cfg *config.Config, kind string, work func(ctx context.Context)) bool {
	profile := cfg.Profile()
	m.wmu.Lock()
	if m.shut {
		m.wmu.Unlock()
		log.Debug().Str("profile", profile).Msg("memory is closing; dropping pending service work")
		return false
	}
	w := m.workers[profile]
	if w == nil {
		w = newWorker()
		m.workers[profile] = w
	}
	m.wmu.Unlock()
	_, ok := w.submit(func() { work(context.Background()) }, kind)
	return ok
}

// Settle blocks until all previously queued work for cfg's profile finishes or wait expires.
func (m *Memory) Settle(cfg *config.Config, wait time.Duration) bool {
	return m.settle(cfg.Profile(), wait)
}

// settle blocks until all previously queued work for profile finishes or wait expires.
func (m *Memory) settle(profile string, wait time.Duration) bool {
	m.wmu.Lock()
	w := m.workers[profile]
	m.wmu.Unlock()
	if w == nil {
		return true
	}
	sentinel, ok := w.submit(func() {}, writeTask)
	if !ok {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-sentinel.over:
		return true
	case <-timer.C:
		return false
	}
}

// Begin notifies a Starter memory service that a turn started, with secrets redacted from Message and Previous.
func (m *Memory) Begin(ctx context.Context, cfg *config.Config, session string, turn Turn) {
	service, name, ok := m.serving(cfg)
	if !ok {
		return
	}
	starter, ok := service.(Starter)
	if !ok {
		return
	}
	turn.Message, turn.Previous = masked(turn.Message), masked(turn.Previous)
	if _, _, err := m.bounded(ctx, cfg, name, "turn", func(ctx context.Context) (string, error) {
		return "", starter.Started(ctx, session, turn)
	}); err != nil {
		log.Debug().Str("service", name).Err(err).Msg("failed to notify memory service of turn start")
	}
}

// Recall queries the profile's memory service for message, using query rewriting when enabled and storing the ask for post-turn prefetch.
// Trivial messages clear any prior ask and return "". Large recalls may spill to a file if PrefetchSpill is enabled.
func (m *Memory) Recall(ctx context.Context, cfg *config.Config, session, message string) string {
	if Trivial(message) {
		m.amu.Lock()
		delete(m.asked, session)
		m.amu.Unlock()
		return ""
	}
	service, name, ok := m.serving(cfg)
	if !ok {
		return ""
	}
	ask := m.Rewrite(ctx, cfg, masked(message))
	m.remember(session, ask)
	recalled, _, err := m.bounded(ctx, cfg, name, "recall", func(ctx context.Context) (string, error) {
		return service.Recall(ctx, session, ask)
	})
	if err != nil {
		log.Debug().Str("service", name).Err(err).Msg("memory service recall failed")
		return ""
	}
	recalled = strings.TrimSpace(recalled)
	if recalled != "" && m.Own(cfg).GetBool(memoryconfig.PrefetchSpill) {
		budget := tools.BudgetFor(cfg, 0)
		recalled = tools.SpillContext(ctx, &tools.Env{Config: cfg}, recalled, name+" memory recall", session, budget.Threshold(tools.Def{}),
			budget.Preview)
	}
	return recalled
}

// remember saves the turn's Ask so Keep can enqueue a background prefetch after the turn finishes.
func (m *Memory) remember(session string, ask Ask) {
	m.amu.Lock()
	defer m.amu.Unlock()
	if len(m.asked) >= mostAsked {
		clear(m.asked)
	}
	m.asked[session] = ask
}

// mostAsked caps the number of per-session Ask entries retained simultaneously.
const mostAsked = 1024

// Unask discards the stored Ask for a cancelled or failed turn so subsequent turns do not prefetch on it.
func (m *Memory) Unask(session string) {
	m.amu.Lock()
	defer m.amu.Unlock()
	delete(m.asked, session)
}

// Keep syncs the completed exchange to the profile's service and queues background prefetch for the next turn when applicable.
func (m *Memory) Keep(cfg *config.Config, session string, turn Exchange) {
	m.amu.Lock()
	ask, asked := m.asked[session]
	delete(m.asked, session)
	m.amu.Unlock()
	service, name, ok := m.serving(cfg)
	if !ok {
		return
	}
	turn = Exchange{User: masked(turn.User), Assistant: masked(turn.Assistant)}
	m.later(cfg, writeTask, func(ctx context.Context) {
		m.gated(cfg, name, "sync", func() error { return service.Sync(ctx, session, turn) })
	})
	queuer, queues := service.(Queuer)
	if !queues || !asked || Trivial(ask.Message) {
		return
	}
	m.later(cfg, prefetchTask, func(ctx context.Context) {
		m.gated(cfg, name, "queue", func() error { return queuer.Queue(ctx, session, ask) })
	})
}

// Compact notifies the profile's memory service of compacted conversation exchanges on the profile worker.
func (m *Memory) Compact(cfg *config.Config, session string, conversation []Exchange) {
	service, name, ok := m.serving(cfg)
	if !ok || len(conversation) == 0 {
		return
	}
	conversation = maskedAll(conversation)
	m.later(cfg, writeTask, func(ctx context.Context) {
		m.gated(cfg, name, "compacted", func() error { return service.Compacted(ctx, session, conversation) })
	})
}

// End notifies the profile's memory service that session closed and clears any stored Ask for that session.
func (m *Memory) End(cfg *config.Config, session string, conversation []Exchange) {
	m.amu.Lock()
	delete(m.asked, session)
	m.amu.Unlock()
	service, name, ok := m.serving(cfg)
	if !ok || len(conversation) == 0 {
		return
	}
	conversation = maskedAll(conversation)
	m.later(cfg, writeTask, func(ctx context.Context) {
		m.gated(cfg, name, "ended", func() error { return service.Ended(ctx, session, conversation) })
	})
}

// Delegated notifies a Delegator memory service of a completed subagent task on the profile worker.
func (m *Memory) Delegated(cfg *config.Config, session string, delegation Delegation) {
	service, name, ok := m.serving(cfg)
	if !ok {
		return
	}
	delegator, ok := service.(Delegator)
	if !ok {
		return
	}
	delegation.Task, delegation.Result = masked(delegation.Task), masked(delegation.Result)
	m.later(cfg, writeTask, func(ctx context.Context) {
		m.gated(cfg, name, "delegated", func() error { return delegator.Delegated(ctx, session, delegation) })
	})
}

// maskedAll returns a copy of conversation with secrets redacted from each exchange.
func maskedAll(conversation []Exchange) []Exchange {
	out := make([]Exchange, len(conversation))
	for i, exchange := range conversation {
		out[i] = Exchange{User: masked(exchange.User), Assistant: masked(exchange.Assistant)}
	}
	return out
}

// PreCompress requests a pre-compaction checkpoint from a Checkpointer service after draining queued work.
// When required is true, missing checkpoint support or checkpoint errors abort compaction.
func (m *Memory) PreCompress(ctx context.Context, cfg *config.Config, session string, folded []*sessionsv1.Message, required bool) (string, error) {
	service, name, ok := m.serving(cfg)
	if !ok {
		if required {
			return "", errors.New("This profile does not have a checkpoint-capable memory service, so summarization is blocked while Require a checkpoint is enabled. Select a checkpoint-capable service in /memory, or disable Require a checkpoint in /settings.")
		}
		return "", nil
	}
	kind, _ := m.Uses(cfg)
	checkpointer, has := service.(Checkpointer)
	if required && (!has || !kind.Checkpoints) {
		return "", errors.New(kind.Title + " does not save session checkpoints, so summarization is blocked while Require a checkpoint is enabled. Select a checkpoint-capable service in /memory, or disable Require a checkpoint in /settings.")
	}
	if !has {
		return "", nil
	}
	m.Settle(cfg, drainBound)
	began := time.Now()
	var kept string
	var err error
	recovered(func() { kept, err = checkpointer.Checkpoint(ctx, session, maskedAll(exchanges(folded)), required) })
	if err != nil {
		m.tell("checkpoint", "failed", began)
		if required {
			return "", fmt.Errorf("memory service %s failed to save a session checkpoint, blocking summarization: %w", kind.Title, err)
		}
		log.Debug().Str("service", name).Err(err).Msg("memory service pre-compaction checkpoint failed")
		return "", nil
	}
	m.tell("checkpoint", "ok", began)
	return strings.TrimSpace(kept), nil
}

// Stuck returns the count of overdue in-flight calls and consecutively skipped calls for cfg's profile.
func (m *Memory) Stuck(cfg *config.Config) (stuck, skipped int) {
	recallStuck, recallSkipped := m.recalls.standing(cfg.Profile())
	callStuck, callSkipped := m.calls.standing(cfg.Profile())
	return recallStuck + callStuck, recallSkipped + callSkipped
}

// Drained reports the Drain outcome from the most recent Close call.
func (m *Memory) Drained() Drain {
	m.wmu.Lock()
	defer m.wmu.Unlock()
	return m.drained
}

// drain shuts down all workers, waits up to drainBound for queued tasks, and cancels remaining pending tasks.
func (m *Memory) drain() {
	m.wmu.Lock()
	m.shut = true
	workers := make([]*worker, 0, len(m.workers))
	for _, w := range m.workers {
		workers = append(workers, w)
	}
	m.wmu.Unlock()
	var tracked []*task
	owner := map[*task]*worker{}
	for _, w := range workers {
		w.shut()
		for _, t := range w.tasks() {
			tracked = append(tracked, t)
			owner[t] = w
		}
	}
	deadline := time.Now().Add(drainBound)
	for _, t := range tracked {
		wait := time.Until(deadline)
		if wait <= 0 {
			break
		}
		timer := time.NewTimer(wait)
		select {
		case <-t.over:
		case <-timer.C:
		}
		timer.Stop()
	}
	state := Drain{Status: "drained"}
	for _, t := range tracked {
		if t.ended() {
			continue
		}
		state.Status = "timed out"
		switch {
		case !owner[t].cancel(t):
			state.Running++
		case t.kind == prefetchTask:
			state.Prefetches++
		default:
			state.Writes++
		}
	}
	m.wmu.Lock()
	m.drained = state
	m.wmu.Unlock()
	if state.Status != "drained" {
		log.Warn().Msgf("Memory shutdown timed out after %s: dropped %d pending writes and %d recalls, %d calls still running",
			drainBound, state.Writes, state.Prefetches, state.Running)
	}
}

// moments holds the synchronization and gating state initialized by New.
type moments struct {
	// recalls and calls enforce separate circuit breakers for foreground vs background calls.
	recalls, calls *gate
	tokens         atomic.Uint64
	// Per-profile serial workers and shutdown state.
	wmu     sync.Mutex
	workers map[string]*worker
	shut    bool
	drained Drain
	// asked retains each session's most recent Ask for post-turn background prefetching.
	amu   sync.Mutex
	asked map[string]Ask
	// telling holds the optional lifecycle telemetry callback.
	telling atomic.Pointer[func(Told)]
}
