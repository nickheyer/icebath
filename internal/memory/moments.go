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

	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Who wrote a turn, as a chat app tells it. Empty where nobody says
type Author struct {
	ID, Name string
	Bot      bool
}

// A turn of a session as it begins: its number among the session's turns, 1 for the first, the message, who wrote it, the model that
// answers it, and the last message the user sent before it, empty for none
type Turn struct {
	Number   int
	Message  string
	Author   Author
	Model    string
	Previous string
}

// What memory is searched with for a turn: the message the user sent, and the question a helper model made of it with what memory
// knows to look for, the message itself when none was made
type Ask struct {
	Message, Query string
}

// The work of a subagent of a session once it ended: the task it was handed, what it answered, and its own session
type Delegation struct {
	Task, Result, Child string
}

// Service told of each turn of a session as the turn begins, with who wrote it
type Starter interface {
	Started(ctx context.Context, session string, turn Turn) error
}

// Service that recalls in the background after a turn for the next one, which its next Recall hands out at once
type Queuer interface {
	Queue(ctx context.Context, session string, ask Ask) error
}

// Service told of the work of a subagent of a session once the subagent ended. A subagent runs without the memory of the session that
// delegated, as alpha's do: nothing is recalled for its turns and nothing of them is kept. What it did reaches memory through this alone
type Delegator interface {
	Delegated(ctx context.Context, session string, delegation Delegation) error
}

// One call of a service as memory tells of it: the moment, how it went and how long it took
type Told struct {
	// turn, rewrite, recall, sync, queue, checkpoint, compacted, ended, wrote, delegated
	Call string
	// ok, failed, late (past its bound, left running) or skipped (the service kept being late, so it was not asked)
	Outcome string
	Took    time.Duration
}

// Calls a service is told of, as Told names them
var Calls = []string{"turn", "rewrite", "recall", "sync", "queue", "checkpoint", "compacted", "ended", "wrote", "delegated"}

// Hands memory what is told each call of a service, such as monitoring's counter
func (m *Memory) Telling(tell func(Told)) {
	m.telling.Store(&tell)
}

// Tells of one call
func (m *Memory) tell(call, outcome string, began time.Time) {
	if tell := m.telling.Load(); tell != nil {
		(*tell)(Told{Call: call, Outcome: outcome, Took: time.Since(began)})
	}
}

// Prompts with nothing to search memory with: bare greetings, thanks and go-aheads, followed by nothing but spaces and punctuation
var trivial = regexp.MustCompile(`(?i)^(yes|no|ok|okay|sure|thanks|thank you|y|n|yep|nope|yeah|nah|hi|hey|hello|yo|sup|continue|go ahead|` +
	`do it|proceed|got it|cool|nice|great|done|next|lgtm|k)[\s!?.:;,"'~\x{2018}\x{2019}\x{201c}\x{201d}\x{2014}\x{2013}\x{2026}()\[\]{}<>*&^%$#@+=` +
	"`" + `\x{a0}]*$`)

// Whether a message gives memory nothing to search with: nothing, a slash command, or a bare greeting or acknowledgement, which no recall is
// asked for nor rewritten
func Trivial(message string) bool {
	text := strings.TrimSpace(message)
	return text == "" || strings.HasPrefix(text, "/") || trivial.MatchString(text)
}

// Text as it leaves for an outside service: its secrets masked by a marker that keeps nothing of them
func masked(text string) string {
	return redact.File(text, false)
}

// The service the profile uses and the name of its kind. false when it uses none
func (m *Memory) serving(cfg *config.Config) (Service, string, bool) {
	service, ok := m.Service(cfg)
	if !ok {
		return nil, "", false
	}
	kind, _ := m.Uses(cfg)
	return service, kind.Name, true
}

// Longest a service is waited for to recall, as the settings of the profile say
func (m *Memory) limit(cfg *config.Config) time.Duration {
	if bound := m.Own(cfg).GetDuration(memoryconfig.RecallTimeout); bound > 0 {
		return bound
	}
	return memoryconfig.DefaultRecallTimeout
}

// What a bounded call came back with
type answered struct {
	text string
	err  error
}

// One call a turn waits for, run in the background and waited for up to the profile's bound: its answer and whether it came in time. A
// call past the bound keeps running, its answer let go when it comes, and counts toward the gate, which stops asking a service whose
// calls keep running late until one answers again
func (m *Memory) bounded(ctx context.Context, cfg *config.Config, service, call string, run func(ctx context.Context) (string, error)) (string,
	bool, error) {
	began := time.Now()
	key, token, bound := gateKey{profile: cfg.Profile(), service: service}, m.tokens.Add(1), m.limit(cfg)
	if admitted, stuck, skipped := m.recalls.enter(key, token, bound); !admitted {
		if skipped == 1 || skipped%100 == 0 {
			log.Warn().Str("service", service).Str("profile", key.profile).Msgf("The memory service has %d calls running past their time "+
				"limit, so it is not asked until it answers again (%d skipped)", stuck, skipped)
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
		log.Warn().Str("service", service).Str("profile", key.profile).Msgf("The memory service took longer than %s to %s, so the turn "+
			"continues without it. The call keeps running, and its result is discarded", bound, call)
		m.tell(call, "late", began)
		return "", false, nil
	case <-ctx.Done():
		return "", false, ctx.Err()
	}
}

// One call in the background, asked unless the service's calls keep running past the stall: whether it was asked, and how it went
func (m *Memory) gated(cfg *config.Config, service, call string, run func() error) {
	began := time.Now()
	key, token := gateKey{profile: cfg.Profile(), service: service}, m.tokens.Add(1)
	if admitted, stuck, skipped := m.calls.enter(key, token, stall); !admitted {
		if skipped == 1 || skipped%100 == 0 {
			log.Warn().Str("service", service).Str("profile", key.profile).Msgf("The memory service has %d calls stuck for over %s, so session "+
				"events are not sent to it until it responds again (%d skipped)", stuck, stall, skipped)
		}
		m.tell(call, "skipped", began)
		return
	}
	var err error
	recovered(func() { err = run() })
	m.calls.leave(key, token, err == nil)
	if err != nil {
		log.Debug().Str("service", service).Err(err).Msg("The memory service did not take " + call)
		m.tell(call, "failed", began)
		return
	}
	m.tell(call, "ok", began)
}

// Queues the work on the worker of the profile, which runs its tasks one at a time in order. false once memory closed
func (m *Memory) later(cfg *config.Config, kind string, work func(ctx context.Context)) bool {
	profile := cfg.Profile()
	m.wmu.Lock()
	if m.shut {
		m.wmu.Unlock()
		log.Debug().Str("profile", profile).Msg("Memory is closing, so pending service work is dropped")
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

// Waits until the work queued for the profile's service before now ran, up to the wait. false when it did not in time
func (m *Memory) Settle(cfg *config.Config, wait time.Duration) bool {
	return m.settle(cfg.Profile(), wait)
}

// Waits until the work queued for the service of the profile of the name before now ran, up to the wait. false when it did not in time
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

// Tells the service of the profile a turn of the session begins, waited for up to the bound of a recall: alpha's on_turn_start. The
// message and the one before it leave with their secrets masked, who wrote it and the model as they are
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
		log.Debug().Str("service", name).Err(err).Msg("The memory service was not notified about the turn")
	}
}

// What the service of the profile recalls for the turn's message, the one recall of a turn: none for a message that gives nothing to
// search with. Else searched with the question a helper model makes of it, as the session's helper models on the context make it, and
// waited for up to the profile's bound. A long recall is saved to a file the model reads when the settings say so. The turn's ask is kept
// for the recall queued once the turn ends, and a message with nothing to search with leaves none, so no ask of an earlier turn is queued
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
		log.Debug().Str("service", name).Err(err).Msg("The memory service recalled nothing")
		return ""
	}
	recalled = strings.TrimSpace(recalled)
	if recalled != "" && m.Own(cfg).GetBool(memoryconfig.PrefetchSpill) {
		budget := tools.BudgetFor(cfg, 0)
		recalled = tools.Spill(&tools.Env{Config: cfg}, recalled, name+" memory recall", session, budget.Threshold(tools.Def{}), budget.Preview)
	}
	return recalled
}

// Keeps the ask of the session's turn for the recall queued once it ends
func (m *Memory) remember(session string, ask Ask) {
	m.amu.Lock()
	defer m.amu.Unlock()
	if len(m.asked) >= mostAsked {
		clear(m.asked)
	}
	m.asked[session] = ask
}

// Most sessions whose last ask is kept at once
const mostAsked = 1024

// Unask forgets the ask of the session's turn that ended with nothing to keep, such as one stopped or failed, so no later turn queues a
// recall on it
func (m *Memory) Unask(session string) {
	m.amu.Lock()
	defer m.amu.Unlock()
	delete(m.asked, session)
}

// Keep sends the service the exchange that ended a session turn, then makes it recall in the background for the next turn using this
// turn's request, both in order on the profile's worker. A turn without searchable text in its message does not queue a recall, and the
// ask is taken once, so a turn that recalled nothing never queues the ask of an earlier one.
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

// Hands the service the messages of a session whose context was compacted, on the profile's worker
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

// Hands the service every message of a session that closed, on the profile's worker, and forgets the session's ask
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

// Tells the service of the profile of the work of a subagent of the session once it ended, on the profile's worker: alpha's on_delegation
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

// Exchanges with their secrets masked
func maskedAll(conversation []Exchange) []Exchange {
	out := make([]Exchange, len(conversation))
	for i, exchange := range conversation {
		out[i] = Exchange{User: masked(exchange.User), Assistant: masked(exchange.Assistant)}
	}
	return out
}

// What the service of the profile keeps of what a compaction of the session is about to fold away, handed the exchanges of the user and
// the agent of those messages alone (alpha's evidence), after what was queued for it ran: what it hands the summary to keep, empty for
// nothing. With required, as the settings ask for a durable checkpoint before every compaction, a profile whose service keeps none, or
// one that failed to, is refused in words, which stops the compaction. Otherwise a service that fails is let be
func (m *Memory) PreCompress(ctx context.Context, cfg *config.Config, session string, folded []*sessionsv1.Message, required bool) (string, error) {
	service, name, ok := m.serving(cfg)
	if !ok {
		if required {
			return "", errors.New("This profile has no memory service that saves session checkpoints, so the session is not summarized while Require " +
				"a checkpoint is on. Pick a memory service that saves checkpoints in /memory, or turn Require a checkpoint off in /settings.")
		}
		return "", nil
	}
	kind, _ := m.Uses(cfg)
	checkpointer, has := service.(Checkpointer)
	if required && (!has || !kind.Checkpoints) {
		return "", errors.New(kind.Title + " does not save session checkpoints, so the session is not summarized while Require a checkpoint is on. " +
			"Pick a memory service that saves checkpoints in /memory, or turn Require a checkpoint off in /settings.")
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
			return "", fmt.Errorf("The memory service %s did not save a session checkpoint, so the session was not summarized: %w", kind.Title, err)
		}
		log.Debug().Str("service", name).Err(err).Msg("The memory service kept nothing before the compaction")
		return "", nil
	}
	m.tell("checkpoint", "ok", began)
	return strings.TrimSpace(kept), nil
}

// Calls of the profile's service running past their bound now, and those skipped in a row as it kept being late
func (m *Memory) Stuck(cfg *config.Config) (stuck, skipped int) {
	recallStuck, recallSkipped := m.recalls.standing(cfg.Profile())
	callStuck, callSkipped := m.calls.standing(cfg.Profile())
	return recallStuck + callStuck, recallSkipped + callSkipped
}

// How the last close let go of the work queued for the services
func (m *Memory) Drained() Drain {
	m.wmu.Lock()
	defer m.wmu.Unlock()
	return m.drained
}

// Shuts every worker, gives the work queued a bounded while to run in order, then lets go of what has not started, telling how much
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
		log.Warn().Msgf("Memory closed after %s and dropped pending service work: %d writes and %d recalls never ran, %d calls still running",
			drainBound, state.Writes, state.Prefetches, state.Running)
	}
}

// Parts of the host the moments keep, made by New
type moments struct {
	// Calls a turn waits for and calls in the background, each gated apart, and the tokens of the calls
	recalls, calls *gate
	tokens         atomic.Uint64
	// Workers of the profiles, whether memory closed for good, and how the last close drained
	wmu     sync.Mutex
	workers map[string]*worker
	shut    bool
	drained Drain
	// Ask of the last turn of each session, for the recall queued as it ends
	amu   sync.Mutex
	asked map[string]Ask
	// What is told each call of a service, nil until one is handed over
	telling atomic.Pointer[func(Told)]
}
