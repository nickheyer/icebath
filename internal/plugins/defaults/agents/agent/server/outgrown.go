package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// What a session keeps of its turns that failed because it outgrew the model's context window. r.mu held
type outgrowth struct {
	// What a chat that follows the session hands its next session, nil while none waits. While set, no turn of the session starts
	hand *handing
	// Retries of the active goal of a session no chat starts over
	goal goalTry
}

// The message of the turn that failed, whether the chat's next session sends it again, and whether that session took it. r.mu held
type handing struct {
	input  queued
	again  bool
	taken  bool
	closed bool
	done   chan struct{}
}

// How long a session holds its turns for a chat that does not start over, such as one whose connection closed before it heard the failure
const outgrownWait = time.Minute

// Ends the request id of a message sent again in the chat's next session, which is never sent again
const againMark = ":outgrown"

// Retries of the active goal after turns that outgrew the context window in a row (upstream tui_gateway/server.py:1851)
const goalRetries = 1

const (
	goalOnceMore       = "Trying the goal once more."
	goalOutgrownReason = "the session outgrew the model's context window twice in a row"
	goalOutgrownNote   = "Goal paused after the session outgrew the model's context window twice in a row. Run /compress, then /goal " +
		"resume to continue."
)

// Retries of the goal set at created with the text goal
type goalTry struct {
	created time.Time
	goal    string
	tries   int
}

func (t goalTry) of(g *goalState) bool {
	return t.created.Equal(g.Created) && t.goal == g.Goal
}

// heldOver reports whether the session holds its turns for the chat's next session. r.mu held
func (r *run) heldOver() bool {
	return r.outgrown.hand != nil
}

// chatted reports whether a chat app follows the session, the one watcher with no backlog (Chats.Follow). r.mu held
func (r *run) chatted() bool {
	for _, behind := range r.watchers {
		if behind == nil {
			return true
		}
	}
	return false
}

// outgrew follows the end of a turn. r.mu held, before the turn's claim settles
func (a *Agent) outgrew(r *run, q queued, exit string, err error) {
	if !exhaustedExit(exit) {
		if err == nil {
			r.outgrown.goal = goalTry{}
		}
		return
	}
	// A session no chat starts over keeps going toward its goal (upstream tui_gateway/prompt_turn.py:101)
	if !r.chatted() {
		if r.child == nil && !r.delegated && !r.oneshot && !r.finite.Load() && !q.auto {
			a.aside(func() { a.goalOutgrown(r) })
		}
		return
	}
	if r.outgrown.hand != nil {
		return
	}
	h := &handing{input: q, again: r.sendsAgain(q), done: make(chan struct{})}
	r.outgrown.hand = h
	if !a.aside(func() { a.awaitHanding(r, h) }) {
		r.outgrown.hand = nil
	}
}

// sendsAgain applies upstream gateway/run_turn_persistence.py:439-474 to the message of a turn that failed. r.mu held
func (r *run) sendsAgain(q queued) bool {
	if strings.TrimSpace(q.text) == "" || !q.mine() || q.late || q.owed != "" || r.child != nil || r.delegated || r.oneshot ||
		r.finite.Load() {
		return false
	}
	if _, request, ok := keyed(q.admission); ok && strings.HasSuffix(request, againMark) {
		return false
	}
	// A turn with no claim did unknown things, and one that called a tool or showed a reply would repeat them
	c := r.claimed
	if c == nil || c.kept.turn == nil {
		return false
	}
	th := c.kept.turn
	if th.tally.export() != nil || th.reused || strings.TrimSpace(th.final) != "" {
		return false
	}
	return strings.TrimSpace(transport.StripReasoning(r.text.String())) == ""
}

func (a *Agent) awaitHanding(r *run, h *handing) {
	timer := time.NewTimer(outgrownWait)
	defer timer.Stop()
	select {
	case <-a.ctx.Done():
		return
	case <-h.done:
		return
	case <-timer.C:
	}
	a.keepOn(r, h)
}

// keepOn ends the hold h when no hand-over began and starts what waits in the session
func (a *Agent) keepOn(r *run, h *handing) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if h == nil || r.outgrown.hand != h || h.taken {
		return
	}
	r.outgrown.hand = nil
	h.end()
	if !a.holds(r) {
		return
	}
	if err := a.kick(r); err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not go on with what waited in a session that outgrew the model's context window")
	}
}

// r.mu held
func (h *handing) end() {
	if !h.closed {
		h.closed = true
		close(h.done)
	}
}

// Outgrown ends left for a reset once next took what waited in it, then starts that in next. With next empty, left goes on
func (c Chats) Outgrown(ctx context.Context, left, next string) (gateway.Outgrowth, error) {
	a := c.Agent
	old := a.here(left)
	var h *handing
	if old != nil {
		old.mu.Lock()
		h = old.outgrown.hand
		old.mu.Unlock()
	}
	if next == "" || next == left {
		if old != nil {
			a.keepOn(old, h)
		}
		return gateway.Outgrowth{}, nil
	}
	fresh, err := a.run(next)
	if err != nil {
		if old != nil {
			a.keepOn(old, h)
		}
		return gateway.Outgrowth{}, err
	}
	grown := a.handOver(ctx, left, old, fresh, h)
	err = a.leaveFor(ctx, left, next, sessions.EndReset, hooks.StopNewSession)
	fresh.mu.Lock()
	if kerr := a.kick(fresh); kerr != nil {
		log.Warn().Str("session", next).Err(kerr).Msg("Could not start what a session took from the session it continues")
	}
	fresh.mu.Unlock()
	return grown, err
}

// goesOn reports whether a waiting message goes to the chat's next session: a person's, /init included, and no run's, goal's or notice's
func goesOn(q queued) bool {
	if !q.mine() || q.late || q.owed != "" {
		return false
	}
	if q.ticket != nil {
		_, init := initTyped(q.text)
		return init
	}
	return true
}

// A waiting message with its row of the admission ledger in the session left, or what the ledger answered when it did not admit it
type carriage struct {
	q       queued
	row     string
	refusal error
}

// handOver moves the person's waiting messages of left to fresh, their rows first, then sends the failed message again where it may
func (a *Agent) handOver(ctx context.Context, left string, old, fresh *run, h *handing) gateway.Outgrowth {
	next := fresh.sessionID()
	var candidates []queued
	var principal authority.Principal
	if old != nil {
		if err := old.ledger.settled(ctx); err != nil {
			return gateway.Outgrowth{}
		}
		old.mu.Lock()
		if h != nil && old.outgrown.hand == h {
			h.taken = true
			h.end()
		}
		for _, q := range old.queue {
			if goesOn(q) {
				candidates = append(candidates, q)
			}
		}
		principal = old.principal
		old.mu.Unlock()
	} else {
		// A run of left let go of meanwhile kept what waited for left's next run (leave)
		a.mu.Lock()
		candidates = slices.Clone(a.left[left])
		delete(a.left, left)
		a.mu.Unlock()
	}
	var stays []queued
	keep := func() {
		if old != nil || len(stays) == 0 {
			return
		}
		a.mu.Lock()
		a.left[left] = append(stays, a.left[left]...)
		a.mu.Unlock()
	}
	store, err := a.store()
	if err != nil {
		stays = candidates
		keep()
		return gateway.Outgrowth{}
	}
	found := new(ledger)
	if old != nil {
		found = &old.ledger
	}
	var named []string
	rows := make([]carriage, len(candidates))
	for i, q := range candidates {
		rows[i].q = q
		if !goesOn(q) || q.admission == "" || q.carried {
			continue
		}
		rows[i].row, rows[i].refusal = rowOf(ctx, store, found, left, q.admission)
		if rows[i].row != "" {
			named = append(named, rows[i].row)
		}
	}
	// The rows and the chat's route move in one write before any message does, so a restart finds each message where its row is
	moved, err := fenced(ctx, store, func(epoch authority.Epoch) ([]string, error) {
		return store.Ledger().CarryQueued(ctx, epoch, left, next, named)
	})
	if err != nil {
		log.Warn().Str("session", left).Str("next", next).Err(err).Msg("What waited in a session that outgrew the model's context window " +
			"stays with it")
	}
	var goes []carriage
	for _, g := range rows {
		switch {
		case err != nil, !goesOn(g.q), g.row != "" && !slices.Contains(moved, g.row):
			stays = append(stays, g.q)
		default:
			goes = append(goes, g)
		}
	}
	keep()
	// A message taken out or changed meanwhile left the queue of old, and goes nowhere
	if old != nil && len(goes) > 0 {
		old.mu.Lock()
		held := goes[:0]
		for _, g := range goes {
			at := slices.IndexFunc(old.queue, func(q queued) bool { return q.seq == g.q.seq && q.admission == g.q.admission })
			if at < 0 {
				continue
			}
			old.queue = slices.Delete(old.queue, at, at+1)
			held = append(held, g)
		}
		goes = held
		old.unhold()
		old.publishQueue()
		old.mu.Unlock()
	}
	fresh.mu.Lock()
	fresh.principal = cmp.Or(fresh.principal, principal)
	for _, g := range goes {
		q := g.q
		q.seq, q.idle, q.ticket = 0, false, nil
		if _, init := initTyped(q.text); init {
			q.ticket = a.initTurn(fresh, q.text)
		}
		switch {
		case g.row != "":
			fresh.ledger.kept(q.admission, g.row, nil)
		case q.carried:
			q.admission, q.carried = a.admit(fresh, q.text, q.byline), false
		case g.refusal != nil:
			fresh.ledger.kept(q.admission, "", g.refusal)
		}
		fresh.push(q)
	}
	if len(goes) > 0 {
		fresh.publishQueue()
	}
	fresh.mu.Unlock()
	grown := gateway.Outgrowth{Carried: len(goes)}
	// Nothing is sent again behind messages the person sent after it (upstream gateway/run_turn_persistence.py:448)
	if h == nil || !h.again || len(goes) > 0 {
		return grown
	}
	if grown.Again = a.sendAgain(ctx, store, fresh, h.input, principal); grown.Again {
		grown.Message = h.input.platform
	}
	return grown
}

type admittedRow struct {
	row     authority.Admission
	created bool
}

// sendAgain admits the failed message to fresh under its first request id with againMark, so it runs once, and queues it as it was sent
func (a *Agent) sendAgain(ctx context.Context, store sessions.Store, fresh *run, q queued, principal authority.Principal) bool {
	next := fresh.sessionID()
	fresh.mu.Lock()
	waits := fresh.busy || slices.ContainsFunc(fresh.queue, queued.mine)
	principal = cmp.Or(principal, a.principalOf(fresh))
	fresh.mu.Unlock()
	if waits {
		return false
	}
	if err := fresh.ledger.settled(ctx); err != nil {
		return false
	}
	if pending, err := store.Ledger().List(ctx, next, true); err != nil || len(pending) > 0 {
		return false
	}
	sender, request, ok := keyed(q.admission)
	if !ok {
		sender, request = principal, authority.RequestID("")
	}
	request = againRequest(request)
	// The reply read aloud that the message was spoken over stays in the session left
	text, display := q.text, q.display
	if typed, cut := strings.CutPrefix(text, speechInterrupted+"\n\n"); cut {
		// A chat app's message still shows as its user wrote it
		text, display = typed, q.written
	}
	got, err := fenced(ctx, store, func(epoch authority.Epoch) (admittedRow, error) {
		row, created, err := store.Ledger().Admit(ctx, authority.Input{Epoch: epoch, Principal: sender, Session: next, Request: request,
			Payload: payloadOf(text, q.wants, q.byline)})
		return admittedRow{row: row, created: created}, err
	})
	if err != nil {
		log.Warn().Str("session", next).Err(err).Msg("The message a session that outgrew the model's context window failed on could not be " +
			"sent again in the session that continues it")
		return false
	}
	if !got.created && got.row.Status != authority.AdmissionQueued {
		return false
	}
	key := inputKey(sender, request)
	fresh.ledger.kept(key, got.row.ID, nil)
	fresh.mu.Lock()
	defer fresh.mu.Unlock()
	if slices.ContainsFunc(fresh.queue, func(w queued) bool { return w.admission == key }) {
		return true
	}
	again := q
	again.text, again.display, again.admission = text, display, key
	again.seq, again.idle, again.carried, again.late, again.ticket = 0, false, false, false, nil
	if _, init := initTyped(text); init {
		again.ticket = a.initTurn(fresh, text)
	}
	fresh.push(again)
	fresh.publishQueue()
	return true
}

// againRequest returns request with againMark, or the digest of request with againMark when that passes the longest id the ledger takes
func againRequest(request string) string {
	if again := request + againMark; authority.Identity("request_id", again) == nil {
		return again
	}
	sum := sha256.Sum256([]byte(request))
	return hex.EncodeToString(sum[:]) + againMark
}

// goalOutgrown tries the active goal once more after a turn that outgrew the context window, and pauses it at the next one in a row
func (a *Agent) goalOutgrown(r *run) {
	g, err := a.loadGoal(a.ctx, r.sessionID())
	if err != nil || g == nil || g.Status != agentconfig.GoalActive || g.parked() {
		return
	}
	r.mu.Lock()
	tried := r.outgrown.goal
	if !tried.of(g) {
		tried = goalTry{created: g.Created, goal: g.Goal}
	}
	if prompt := goalPrompt(g); tried.tries < goalRetries && prompt != "" {
		tried.tries++
		r.outgrown.goal = tried
		a.notify(r, goalOnceMore)
		a.continueGoal(r, prompt)
		r.mu.Unlock()
		return
	}
	r.outgrown.goal = goalTry{}
	r.mu.Unlock()
	step := a.haltGoal(a.ctx, r, g, goalOutgrownReason, goalOutgrownNote)
	if step.note == "" {
		return
	}
	r.mu.Lock()
	a.notify(r, step.note)
	r.mu.Unlock()
}
