package approvals

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Prompt choices.
const (
	Once    = "once"
	Session = "session"
	Always  = "always"
	Deny    = "deny"
)

// consent is the set of choices that authorize execution; all other values fail closed.
var consent = strs.Set(Once, Session, Always)

// unrecognized is recorded when a response is neither consent nor Deny; treated as no consent.
const unrecognized = "unrecognized"

// Affirmative aliases accepted from chat clients, each mapped to the narrowest consent (Once).
var choiceAliases = map[string]string{"approve": Once, "approved": Once, "allow": Once}

// Canonical normalizes a prompt response string (trimmed, lowercase, aliases mapped to Once); returns "" for non-string values.
func Canonical(choice any) string {
	text, ok := choice.(string)
	if !ok {
		return ""
	}
	text = strings.ToLower(strings.TrimSpace(text))
	return cmp.Or(choiceAliases[text], text)
}

// Settlement reasons reported to prompt settle hooks.
const (
	SettledResolved    = "resolved"
	SettledClosed      = "session_closed"
	SettledTimeout     = "timeout"
	SettledInterrupted = "interrupted"
	SettledUndelivered = "notify_failed"
)

const undeliveredCause = "the approval prompt could not be delivered"

// Choice represents a prompt option value and display label.
type Choice struct {
	Value string
	Label string
}

// Prompt represents an interactive approval request waiting for a user decision.
type Prompt struct {
	ID string
	// Command is the command or action text shown to the user, with secrets redacted and invisible characters escaped.
	Command string
	// Description explains why the command or action was flagged.
	Description string
	// Keys lists the grant keys authorized by Session or Always responses.
	Keys []string
	// Choices lists available options, with Deny last.
	Choices []Choice
	// SmartDenied indicates the smart reviewer rejected the command, restricting approval to single use.
	SmartDenied bool
	// Created and Deadline mark when the prompt was raised and when it expires.
	Created  time.Time
	Deadline time.Time
	// Title overrides the prompt heading for non-command confirmations (such as destructive slash commands).
	Title string
	// Edits lists proposed file edits for clients that render diffs, or nil when none apply.
	Edits []tools.Edit
	// quiet suppresses approval and human-input hooks (used for user-initiated slash confirmations).
	quiet bool
	// identity is the unredacted rule-evaluation target used to ensure coalesced prompts match identically.
	identity string
}

// heard returns a.hooks unless p is marked quiet.
func (a *Approvals) heard(p Prompt) *hooks.Hooks {
	if p.quiet {
		return nil
	}
	return a.hooks
}

// prompt tracks an active Prompt and its resolution state.
type prompt struct {
	Prompt
	done chan struct{}
	once sync.Once
	// Resolution fields populated when answered.
	choice string
	reason string
	by     string
	// Cancellation reason when resolved without a user choice.
	cancelled string
	expired   bool
	// Override settlement reason when withdrawn explicitly, or empty to derive from wait state.
	ended string
	// unanswerable marks prompts withdrawn because no connected client handles approval prompts.
	unanswerable bool
	// authority records who may resolve this prompt in chat contexts.
	authority Authority
	// denyOnly restricts chat card actions to Deny until the client displays the full command.
	denyOnly bool
	// owner is the background child lease for this prompt, or nil for session-owned prompts.
	owner *Lease
	// at is the current session ID holding this prompt (updated if transferred across continuation); guarded by a.mu.
	at string
	// Callbacks invoked once when the prompt wait finishes; guarded by a.mu.
	settle    func(reason string)
	observers []func(reason string)
}

func (p *prompt) finish() { p.once.Do(func() { close(p.done) }) }

// entry returns the pending prompt with id in session, or nil if not found; a.mu must be held.
func (a *Approvals) entry(session, id string) *prompt {
	if s := a.sessions[session]; s != nil && id != "" {
		for _, p := range s.queue {
			if p.ID == id {
				return p
			}
		}
	}
	return nil
}

// Answer represents a user or transport response to one or more pending prompts.
type Answer struct {
	// ID targets a specific prompt, or the oldest pending prompt when empty.
	ID     string
	Choice string
	// All resolves every pending prompt in the session queue when true.
	All bool
	// Reason records an optional denial explanation from the user.
	Reason string
	// By identifies the responder when answered through an external transport or chat.
	By string
}

// Watch registers notify to be called whenever pending prompts in session id change.
func (a *Approvals) Watch(id string, notify func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.session(id).notify = notify
}

// WatchDeliverable registers check to report whether session id has a watcher that handles approval prompts.
// check runs outside a.mu so callers may inspect external window state without lock-order deadlocks.
func (a *Approvals) WatchDeliverable(id string, check func() bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.session(id)
	s.deliverable = check
	s.rechecked++
}

// deliverable reports whether session id has an attached client that handles approval prompts.
func (a *Approvals) deliverable(id string) bool {
	a.mu.Lock()
	var check func() bool
	if s := a.sessions[id]; s != nil {
		check = s.deliverable
	}
	a.mu.Unlock()
	return check == nil || check()
}

// WithdrawUndeliverable cancels pending prompts in session id when no attached client handles approval prompts.
func (a *Approvals) WithdrawUndeliverable(id string) {
	for {
		a.mu.Lock()
		s := a.sessions[id]
		if s == nil || s.deliverable == nil {
			a.mu.Unlock()
			return
		}
		check, gen := s.deliverable, s.rechecked
		a.mu.Unlock()
		if check() {
			return
		}
		a.mu.Lock()
		s = a.sessions[id]
		if s == nil {
			a.mu.Unlock()
			return
		}
		if s.rechecked != gen {
			a.mu.Unlock()
			continue
		}
		s.rechecked++
		queue := s.queue
		if len(queue) == 0 {
			a.mu.Unlock()
			return
		}
		s.queue = nil
		for _, p := range queue {
			p.cancelled = undeliveredCause
			p.ended = SettledUndelivered
			p.unanswerable = true
			s.noteSettled(p.ID, SettledUndelivered)
		}
		notify := s.notify
		a.mu.Unlock()
		for _, p := range queue {
			p.finish()
		}
		a.tell(id, notify)
		return
	}
}

// Unwatch clears the notifier and deliverable check for session id and cancels all pending prompts.
// Active background-child prompts settle as SettledUndelivered.
func (a *Approvals) Unwatch(id, cause string) {
	a.mu.Lock()
	s := a.sessions[id]
	if s == nil {
		a.mu.Unlock()
		return
	}
	queue := s.queue
	s.queue, s.notify, s.deliverable = nil, nil, nil
	s.rechecked++
	for _, p := range queue {
		p.cancelled = cause
		reason := SettledClosed
		if p.owner != nil && p.owner.active {
			p.cancelled, p.ended = undeliveredCause, SettledUndelivered
			reason = SettledUndelivered
		}
		s.noteSettled(p.ID, reason)
	}
	a.mu.Unlock()
	for _, p := range queue {
		p.finish()
	}
	if len(queue) > 0 {
		a.tell(id, nil)
	}
}

// Release revokes child leases, cancels pending prompts, and discards in-memory session grants, the mode override, and denial counters
// for session. The mode comes back from the session's record through Restore when the session is loaded again.
func (a *Approvals) Release(_ context.Context, session string) {
	a.mu.Lock()
	a.revoke(session)
	a.mu.Unlock()
	a.Unwatch(session, "the session ended before the prompt was answered")
	a.mu.Lock()
	defer a.mu.Unlock()
	a.forget(session)
}

// Continue transfers session grants, the mode override, the deliverable check, denial counts, and active child leases/prompts from previous
// to next, cancelling other pending prompts on previous with cause.
func (a *Approvals) Continue(previous, next, cause string) {
	if previous == next {
		return
	}
	a.mu.Lock()
	var prevDeliverable func() bool
	if prev := a.sessions[previous]; prev != nil {
		prevDeliverable = prev.deliverable
	}
	if prevDeliverable != nil {
		dst := a.session(next)
		if dst.deliverable == nil {
			dst.deliverable = prevDeliverable
			dst.rechecked++
		}
	}
	moved := a.carry(previous, next)
	var notify func()
	if s := a.sessions[next]; s != nil {
		notify = s.notify
	}
	a.mu.Unlock()
	a.Unwatch(previous, cause)
	if len(moved) > 0 {
		a.tell(next, notify)
	}
	a.mu.Lock()
	// Continued sessions inherit the previous session's mode unless already overridden, notifying persistence hooks.
	took := false
	defer func() {
		hooks := a.modeChanged
		a.mu.Unlock()
		if took {
			for _, hook := range hooks {
				hook(next)
			}
		}
	}()
	if left := a.sessions[previous]; left != nil {
		s := a.session(next)
		for key := range left.approved {
			s.approved[key] = true
		}
		if s.mode == "" && left.mode != "" {
			s.mode, took = left.mode, true
		}
		// Whoever followed the session before follows the one that continues it, which follows whom the one before did.
		if followed, ok := a.follows[previous]; ok {
			a.follows[next] = followed
		}
		for follower, followed := range a.follows {
			if followed == previous {
				a.follows[follower] = next
			}
		}
		for _, pid := range left.settledOrder {
			s.noteSettled(pid, left.settled[pid])
		}
	}
	if count := a.denials[previous]; count > 0 {
		a.denials[next] += count
		a.order = append(slices.DeleteFunc(a.order, func(key string) bool { return key == next }), next)
	}
	a.forget(previous)
}

// forget deletes in-memory state for session id; a.mu must be held. The sessions that follow its mode keep the mode they have.
func (a *Approvals) forget(id string) {
	delete(a.sessions, id)
	delete(a.denials, id)
	delete(a.follows, id)
	for follower, followed := range a.follows {
		if followed == id {
			delete(a.follows, follower)
		}
	}
	a.order = slices.DeleteFunc(a.order, func(key string) bool { return key == id })
}

// Observe subscribes fn to pending-prompt updates across all sessions and returns an unsubscribe function.
func (a *Approvals) Observe(fn func(session string, prompts []Prompt)) (stop func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.observers == nil {
		a.observers = map[int]func(string, []Prompt){}
	}
	a.observed++
	key := a.observed
	a.observers[key] = fn
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.observers, key)
	}
}

// Waiting returns all currently pending prompts keyed by session ID.
func (a *Approvals) Waiting() map[string][]Prompt {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string][]Prompt{}
	for id, s := range a.sessions {
		for _, p := range s.queue {
			out[id] = append(out[id], p.Prompt)
		}
	}
	return out
}

// tell invokes the session notifier and all registered global observers.
func (a *Approvals) tell(id string, notify func()) {
	if notify != nil {
		notify()
	}
	a.mu.Lock()
	observers := slices.Collect(maps.Values(a.observers))
	a.mu.Unlock()
	if len(observers) == 0 {
		return
	}
	prompts := a.Pending(id)
	for _, observe := range observers {
		observe(id, prompts)
	}
}

// Pending returns the pending prompts for session id in FIFO order.
func (a *Approvals) Pending(id string) []Prompt {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []Prompt
	if s := a.sessions[id]; s != nil {
		for _, p := range s.queue {
			out = append(out, p.Prompt)
		}
	}
	return out
}

// Resolve applies answer to the targeted, oldest, or all pending prompts in session id and returns the count resolved.
func (a *Approvals) Resolve(id string, answer Answer) int {
	return a.resolve(id, nil, answer, nil)
}

// resolve applies an answer only to the named session. An internal transport carrying a child
// lease follows that lease across Continue while holding the same lock as the queue move.
func (a *Approvals) resolve(id string, lease *Lease, answer Answer, allowed func(p *prompt) bool) int {
	choice := Canonical(answer.Choice)
	if choice != Deny && !consent[choice] {
		log.Warn().Str("session", id).Str("answer", strs.Head(answer.Choice, 40)).
			Msg("Approval response outside once, session, always, or deny treated as no consent")
	}
	a.mu.Lock()
	if lease != nil {
		if lease.a != a || !lease.active || answer.ID == "" {
			a.mu.Unlock()
			return 0
		}
		id = lease.session
	}
	s := a.sessions[id]
	if s == nil || len(s.queue) == 0 {
		a.mu.Unlock()
		return 0
	}
	var targets, rest []*prompt
	switch {
	case answer.ID != "":
		for _, p := range s.queue {
			if p.ID == answer.ID && (lease == nil || p.owner == lease) {
				targets = append(targets, p)
			} else {
				rest = append(rest, p)
			}
		}
		if allowed != nil && len(targets) > 0 && !allowed(targets[0]) {
			a.mu.Unlock()
			return 0
		}
	case answer.All:
		targets = s.queue
	default:
		targets, rest = s.queue[:1], s.queue[1:]
	}
	for _, p := range targets {
		p.choice, p.reason, p.by = chosen(p.Choices, choice), answer.Reason, answer.By
		s.noteSettled(p.ID, SettledResolved)
	}
	s.queue = rest
	notify := s.notify
	a.mu.Unlock()
	for _, p := range targets {
		p.finish()
	}
	if len(targets) > 0 {
		a.tell(id, notify)
	}
	return len(targets)
}

// chosen clamps choice to the options offered by choices, or returns unrecognized for non-consent values.
func chosen(choices []Choice, choice string) string {
	switch {
	case choice == Deny:
		return Deny
	case !consent[choice]:
		return unrecognized
	case !slices.ContainsFunc(choices, func(c Choice) bool { return c.Value == choice }):
		return narrowest(choices, choice)
	}
	return choice
}

// ResolveCard resolves a chat approval card by prompt ID, enforcing deny-only restrictions and optional authority validation under a.mu.
// may must not call back into Approvals.
func (a *Approvals) ResolveCard(session string, answer Answer, may func(Authority) bool) int {
	if answer.ID == "" {
		return 0
	}
	choice := Canonical(answer.Choice)
	return a.resolve(session, nil, Answer{ID: answer.ID, Choice: answer.Choice, Reason: answer.Reason, By: answer.By}, func(p *prompt) bool {
		if choice != Deny && p.denyOnly {
			return false
		}
		return may == nil || may(p.authority)
	})
}

// ResolveCards answers the pending prompts ids names in session with answer when may allows every one of them, and none of them
// otherwise: a deny-only prompt refuses any answer but a deny, and may sees each prompt's ID and recorded authority before anything
// changes. It returns the IDs it resolved, in queue order, and false when it refused. may must not call back into Approvals.
func (a *Approvals) ResolveCards(session string, ids []string, answer Answer, may func(id string, auth Authority) bool) ([]string, bool) {
	choice := Canonical(answer.Choice)
	if choice != Deny && !consent[choice] {
		log.Warn().Str("session", session).Str("answer", strs.Head(answer.Choice, 40)).
			Msg("Approval response outside once, session, always, or deny treated as no consent")
	}
	a.mu.Lock()
	s := a.sessions[session]
	if s == nil || len(s.queue) == 0 {
		a.mu.Unlock()
		return nil, true
	}
	var targets, rest []*prompt
	for _, p := range s.queue {
		if slices.Contains(ids, p.ID) {
			targets = append(targets, p)
		} else {
			rest = append(rest, p)
		}
	}
	for _, p := range targets {
		if choice != Deny && p.denyOnly || may != nil && !may(p.ID, p.authority) {
			a.mu.Unlock()
			return nil, false
		}
	}
	for _, p := range targets {
		p.choice, p.reason, p.by = chosen(p.Choices, choice), answer.Reason, answer.By
		s.noteSettled(p.ID, SettledResolved)
	}
	s.queue = rest
	notify := s.notify
	a.mu.Unlock()
	resolved := make([]string, len(targets))
	for i, p := range targets {
		p.finish()
		resolved[i] = p.ID
	}
	if len(targets) > 0 {
		a.tell(session, notify)
	}
	return resolved, true
}

// Restrict toggles whether chat card interactions on prompt id may only deny it.
func (a *Approvals) Restrict(session, id string, restricted bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p := a.entry(session, id); p != nil {
		p.denyOnly = restricted
	}
}

// Withdraw cancels a single pending prompt with cause and returns true if it was still pending.
func (a *Approvals) Withdraw(session, id, cause string) bool {
	a.mu.Lock()
	p := a.entry(session, id)
	if p == nil {
		a.mu.Unlock()
		return false
	}
	s := a.sessions[session]
	s.queue = slices.DeleteFunc(s.queue, func(q *prompt) bool { return q == p })
	p.cancelled = cause
	s.noteSettled(p.ID, cmp.Or(p.ended, SettledClosed))
	notify := s.notify
	a.mu.Unlock()
	p.finish()
	a.tell(session, notify)
	return true
}

// Settle registers a single callback invoked once when prompt id leaves the pending state, returning false if already resolved.
func (a *Approvals) Settle(session, id string, settle func(reason string)) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.entry(session, id)
	if p == nil {
		return false
	}
	p.settle = settle
	return true
}

// ObserveSettle appends a settlement observer callback for prompt id, firing immediately if id already settled recently, and returns
// false only when id is neither pending nor in the recent settlement history.
func (a *Approvals) ObserveSettle(session, id string, observe func(reason string)) bool {
	if id == "" {
		return false
	}
	a.mu.Lock()
	if p := a.entry(session, id); p != nil {
		p.observers = append(p.observers, observe)
		a.mu.Unlock()
		return true
	}
	reason, ok := "", false
	if s := a.sessions[session]; s != nil {
		reason, ok = s.settled[id]
	}
	a.mu.Unlock()
	if !ok {
		return false
	}
	if observe != nil {
		func() {
			defer func() {
				if p := recover(); p != nil {
					log.Debug().Str("session", session).Str("prompt", id).Msgf("An approval settle hook failed: %v", p)
				}
			}()
			observe(reason)
		}()
	}
	return true
}

// Ack reports whether prompt id is still pending in session.
func (a *Approvals) Ack(session, id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.entry(session, id) != nil
}

// Authorities returns a snapshot of authorized approvers for each pending prompt in session, keyed by prompt ID.
func (a *Approvals) Authorities(session string) map[string]Authority {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]Authority{}
	if s := a.sessions[session]; s != nil {
		for _, p := range s.queue {
			authority := p.authority
			authority.Approvers = slices.Clone(authority.Approvers)
			out[p.ID] = authority
		}
	}
	return out
}

// Blocked returns the total number of pending approval prompts across all sessions.
func (a *Approvals) Blocked() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	count := 0
	for _, s := range a.sessions {
		count += len(s.queue)
	}
	return count
}

// narrowest downgrades Always -> Session -> Once -> Deny until a choice offered by choices is matched.
func narrowest(choices []Choice, choice string) string {
	offered := func(value string) bool {
		return slices.ContainsFunc(choices, func(c Choice) bool { return c.Value == value })
	}
	for _, step := range []struct{ from, to string }{{Always, Session}, {Session, Once}} {
		if choice == step.from {
			choice = step.to
			if offered(choice) {
				return choice
			}
		}
	}
	if offered(choice) {
		return choice
	}
	return Deny
}

// outcome describes how an interactive approval wait finished.
type outcome struct {
	choice       string
	reason       string
	by           string
	cancelled    string
	undelivered  bool
	unanswerable bool
	transported  bool
}

// watched reports whether session id has an active UI/chat prompt notifier.
func (a *Approvals) watched(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[id] != nil && a.sessions[id].notify != nil
}

// await enqueues p and blocks until answered, timed out, or cancelled.
func (a *Approvals) await(ctx context.Context, c Context, p Prompt) outcome {
	return a.awaitQueued(ctx, c, p, nil)
}

// fireUndelivered emits request and SettledUndelivered resolution hooks for prompts that cannot be delivered.
func (a *Approvals) fireUndelivered(ctx context.Context, c Context, p Prompt) {
	human, asked := humanInput(ctx, c, p), approval(ctx, c, p, c.surface())
	a.heard(p).Fire(ctx, c.Config, human)
	a.heard(p).Fire(ctx, c.Config, asked)
	a.heard(p).Fire(context.WithoutCancel(ctx), c.Config, hooks.HumanAnswered{HumanInput: human, Outcome: SettledUndelivered})
	a.heard(p).Fire(context.WithoutCancel(ctx), c.Config, hooks.Approved{Approval: asked, Choice: SettledUndelivered, Cancelled: undeliveredCause})
}

// awaitQueued enqueues p (or coalesces onto an identical pending prompt with the same owner and authority) and waits for resolution.
// queued, if non-nil, is called with the new prompt ID immediately after enqueueing (skipped when coalescing).
func (a *Approvals) awaitQueued(ctx context.Context, c Context, p Prompt, queued func(id string)) outcome {
	limit := timeout(c.Config)
	authority := c.Authority()
	// Route prompts to the lease's active session when running under a background child lease.
	home := c.Session
	for {
		a.mu.Lock()
		if l := c.Lease; l != nil {
			if !l.active || !l.deliverableLocked() {
				ended := !l.active
				a.mu.Unlock()
				if ended {
					// Emit hooks when a child's lease was released before delivery.
					a.fireUndelivered(ctx, c, p)
				}
				return outcome{cancelled: undeliveredCause, undelivered: true}
			}
			home = l.session
		}
		s := a.session(home)
		if check, gen := s.deliverable, s.rechecked; check != nil {
			a.mu.Unlock()
			if !check() {
				a.fireUndelivered(ctx, c, p)
				return outcome{cancelled: undeliveredCause, undelivered: true, unanswerable: true}
			}
			a.mu.Lock()
			if l := c.Lease; l != nil {
				if !l.active || !l.deliverableLocked() {
					ended := !l.active
					a.mu.Unlock()
					if ended {
						a.fireUndelivered(ctx, c, p)
					}
					return outcome{cancelled: undeliveredCause, undelivered: true}
				}
				if l.session != home {
					a.mu.Unlock()
					continue
				}
			}
			cur := a.sessions[home]
			if cur != s || cur.rechecked != gen {
				a.mu.Unlock()
				continue
			}
		}
		var leader *prompt
		for _, waiting := range s.queue {
			if waiting.owner == c.Lease && waiting.identity == p.identity && waiting.Command == p.Command && slices.Equal(waiting.Keys, p.Keys) &&
				sameAnswerers(waiting.authority, authority) {
				leader = waiting
				break
			}
		}
		if leader == nil {
			break
		}
		a.mu.Unlock()
		// Emit coalesced approval hooks for the follower wait.
		asked := approval(ctx, c, p, c.surface())
		asked.Coalesced = true
		a.heard(p).Fire(ctx, c.Config, asked)
		out, again := a.follow(ctx, c, leader)
		if again {
			continue
		}
		a.heard(p).Fire(context.WithoutCancel(ctx), c.Config, hooks.Approved{Approval: asked, Choice: choiceOf(out), Cancelled: out.cancelled,
			By: out.by})
		return out
	}
	// Preserve preassigned ID when also dispatching through an external transport.
	p.ID, p.Created, p.Deadline = cmp.Or(p.ID, strs.Random(16)), time.Now(), time.Now().Add(limit)
	entry := &prompt{Prompt: p, done: make(chan struct{}), authority: authority, denyOnly: true, owner: c.Lease, at: home}
	s := a.session(home)
	s.queue = append(s.queue, entry)
	notify := s.notify
	a.mu.Unlock()
	human, asked := humanInput(ctx, c, p), approval(ctx, c, p, c.surface())
	a.heard(p).Fire(ctx, c.Config, human)
	a.heard(p).Fire(ctx, c.Config, asked)
	a.tell(home, notify)
	if queued != nil {
		queued(p.ID)
	}
	result := a.put(ctx, c, entry, limit)
	choice := choiceOf(result)
	a.heard(p).Fire(context.WithoutCancel(ctx), c.Config, hooks.HumanAnswered{HumanInput: human, Outcome: choice})
	a.heard(p).Fire(context.WithoutCancel(ctx), c.Config, hooks.Approved{Approval: asked, Choice: choice, Cancelled: result.cancelled,
		By: result.by})
	return result
}

// follow waits for a coalesced leader prompt; returns again=true if the leader resolved as Once and this caller must re-prompt.
func (a *Approvals) follow(ctx context.Context, c Context, leader *prompt) (outcome, bool) {
	state := a.wait(ctx, c, leader, time.Until(leader.Deadline))
	a.mu.Lock()
	choice, reason, by, expired, cancelled, ended, unanswerable := leader.choice, leader.reason, leader.by, leader.expired, leader.cancelled,
		leader.ended, leader.unanswerable
	a.mu.Unlock()
	if state == waitSet && choice == "" && expired {
		state = waitTimeout
	}
	switch {
	case state == waitInterrupted:
		return outcome{choice: Deny, cancelled: cause(ctx)}, false
	case state == waitTimeout:
		return outcome{}, false
	case choice == Once:
		return outcome{}, true
	case choice == "":
		return outcome{cancelled: cmp.Or(cancelled, "the turn ended before the prompt was answered"), undelivered: ended == SettledUndelivered,
			unanswerable: unanswerable}, false
	}
	return outcome{choice: choice, reason: reason, by: by}, false
}

// put waits on entry, removes it from the queue, notifies clients, and invokes settle hooks once.
func (a *Approvals) put(ctx context.Context, c Context, entry *prompt, limit time.Duration) outcome {
	state := a.wait(ctx, c, entry, limit)
	a.mu.Lock()
	removed := false
	var notify func()
	// Use entry.at in case Continue migrated this prompt's lease while waiting.
	at := entry.at
	if s := a.sessions[at]; s != nil {
		before := len(s.queue)
		s.queue = slices.DeleteFunc(s.queue, func(q *prompt) bool { return q == entry })
		removed = len(s.queue) != before
		notify = s.notify
	}
	if entry.choice == "" && state == waitTimeout {
		entry.expired = true
	}
	if state == waitInterrupted {
		entry.cancelled = cause(ctx)
	}
	result := outcome{choice: entry.choice, reason: entry.reason, by: entry.by, cancelled: entry.cancelled,
		undelivered:  entry.choice == "" && entry.ended == SettledUndelivered,
		unanswerable: entry.choice == "" && entry.unanswerable}
	hooked := entry.observers
	if entry.settle != nil {
		hooked = append([]func(string){entry.settle}, hooked...)
	}
	entry.settle, entry.observers = nil, nil
	reason := settledBy(state, entry.choice, entry.ended)
	if s := a.sessions[at]; s != nil {
		s.noteSettled(entry.ID, reason)
	}
	a.mu.Unlock()
	entry.finish()
	if removed {
		a.tell(at, notify)
	}
	// Run all settle callbacks once regardless of how the wait ended.
	for _, settle := range hooked {
		func() {
			defer func() {
				if p := recover(); p != nil {
					log.Debug().Str("session", c.Session).Str("prompt", entry.ID).Msgf("An approval settle hook failed: %v", p)
				}
			}()
			settle(reason)
		}()
	}
	switch {
	case state == waitInterrupted:
		return outcome{choice: Deny, cancelled: result.cancelled}
	case result.choice == "" && state == waitSet:
		result.cancelled = cmp.Or(result.cancelled, "the turn ended before the prompt was answered")
	}
	return result
}

const (
	waitSet = iota
	waitTimeout
	waitInterrupted
)

// settledBy maps wait completion state to the settlement reason reported to hooks.
func settledBy(state int, choice, ended string) string {
	switch {
	case choice != "" && state != waitInterrupted:
		return SettledResolved
	case state == waitTimeout:
		return SettledTimeout
	case state == waitInterrupted:
		return SettledInterrupted
	}
	return cmp.Or(ended, SettledClosed)
}

// wait blocks until p is resolved, ctx is cancelled, or limit expires, updating activity every 10s.
func (a *Approvals) wait(ctx context.Context, c Context, p *prompt, limit time.Duration) int {
	deadline := time.NewTimer(max(limit, 0))
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	start, told := time.Now(), false
	defer func() {
		if told {
			c.Activity("")
		}
	}()
	for {
		select {
		case <-p.done:
			return waitSet
		case <-ctx.Done():
			log.Info().Str("session", c.Session).Msg("Approval wait interrupted; defaulting to deny")
			return waitInterrupted
		case <-deadline.C:
			return waitTimeout
		case <-tick.C:
			if c.Activity != nil {
				c.Activity("Waiting for your answer (" + strs.Span(time.Since(start).Truncate(time.Second)) + ").")
				told = true
			}
		}
	}
}

// cause returns the interruption reason for the model.
func cause(ctx context.Context) string {
	if err := context.Cause(ctx); err != nil && err != context.Canceled && err != context.DeadlineExceeded {
		return err.Error()
	}
	return "turn interrupted"
}

// choices builds the ordered list of prompt choices, including Session and Always when lasting grants are permitted.
func choices(session, always bool) []Choice {
	out := []Choice{{Once, "Allow once"}}
	if session {
		out = append(out, Choice{Session, "Allow this session"})
	}
	if always {
		out = append(out, Choice{Always, "Always allow"})
	}
	return append(out, Choice{Deny, "Deny"})
}

// Request is an immutable approval payload sent to external transports, bound by a SHA-256 Digest over all decision fields.
type Request struct {
	SchemaVersion int
	ID            string
	Digest        string
	// Title overrides the heading for non-command confirmations, or empty for standard prompts.
	Title       string
	Command     string
	Description string
	Keys        []string
	// Kind is approvalsconfig.Commands, Code, or Actions.
	Kind           string
	Surface        string
	TimeoutSeconds float64
	// Deadline is when the request expires and defaults to deny.
	Deadline time.Time
	// Choices and Labels list allowed decision values and their display labels, with deny last.
	Choices []string
	Labels  []string
	// SmartDenied indicates the smart reviewer rejected the command.
	SmartDenied bool
	// Edits lists proposed file edits, or nil when none apply.
	Edits []tools.Edit
	// Session, Profile, and Source identify where the prompt originated.
	Session string
	Profile string
	Source  string
}

// Decision is the response returned by an external transport for a Request.
type Decision struct {
	ID     string
	Digest string
	Choice string
	// By identifies the responder (such as a name or address), or empty if unknown.
	By string
	// Reason records an optional denial explanation.
	Reason string
}

// newRequest builds a signed Request for an external transport, restricting choices to Once and Deny unless lasting is true.
func newRequest(c Context, p Prompt, surface, kind string, lasting bool) (Request, error) {
	limit := timeout(c.Config)
	r := Request{SchemaVersion: 2, ID: strs.Random(16), Title: p.Title, Command: p.Command, Description: p.Description, Keys: slices.Clone(p.Keys),
		Kind: kind, Surface: surface, TimeoutSeconds: limit.Seconds(), Deadline: time.Now().Add(limit), SmartDenied: p.SmartDenied,
		Session: c.Session, Profile: c.Config.Profile(), Source: c.Source}
	// Redact secrets and reveal invisible characters in file edits before sending to transports.
	masked := func(text *string) *string {
		if text == nil {
			return nil
		}
		out := display(c.Config, *text)
		return &out
	}
	for _, edit := range p.Edits {
		r.Edits = append(r.Edits, tools.Edit{Path: edit.Path, Before: masked(edit.Before), After: masked(edit.After)})
	}
	for _, choice := range p.Choices {
		if !lasting && choice.Value != Once && choice.Value != Deny {
			continue
		}
		r.Choices, r.Labels = append(r.Choices, choice.Value), append(r.Labels, choice.Label)
	}
	canonical, err := json.Marshal(map[string]any{"schema_version": r.SchemaVersion, "request_id": r.ID, "title": r.Title, "command": r.Command,
		"description": r.Description, "pattern_key": strs.First(r.Keys), "pattern_keys": r.Keys, "kind": r.Kind, "surface": surface,
		"timeout_seconds": r.TimeoutSeconds, "deadline": r.Deadline.UTC().Format(time.RFC3339Nano), "allowed_choices": r.Choices,
		"labels": r.Labels, "smart_denied": r.SmartDenied, "edits": r.Edits, "session_key": c.Session, "profile": r.Profile, "source": r.Source})
	if err != nil {
		return Request{}, err
	}
	sum := sha256.Sum256(canonical)
	r.Digest = hex.EncodeToString(sum[:])
	return r, nil
}

// transportLasts reports whether persistent choices (Session/Always) are permitted via external transports.
func transportLasts(cfg *config.Config) bool {
	return cfg.GetBool(approvalsconfig.TransportLasting)
}

// kindAsked maps a gate noun to its approvalsconfig transport kind constant.
func kindAsked(noun string) string {
	switch noun {
	case codeSpec.noun:
		return approvalsconfig.Code
	case actionSpec.noun:
		return approvalsconfig.Actions
	}
	return approvalsconfig.Commands
}

// picked resolves the configured external transport for kind, returning whether one is selected, the Transport (nil if unavailable), the
// unexpanded setting value for logging, and whether builtin fallback is enabled.
func (a *Approvals) picked(c Context, kind string) (bool, *Transport, string, bool) {
	name := strings.ToLower(strings.TrimSpace(c.Config.GetString(approvalsconfig.Transport)))
	if name == "" || name == approvalsconfig.Builtin || !slices.Contains(c.Config.GetStringSlice(approvalsconfig.TransportKinds), kind) {
		return false, nil, "", false
	}
	written := strings.TrimSpace(cast.ToString(c.Config.Written(approvalsconfig.Transport)))
	fallback := strings.ToLower(strings.TrimSpace(c.Config.GetString(approvalsconfig.TransportFallback))) == approvalsconfig.Builtin
	transports := a.Of(c.Config)
	i := slices.IndexFunc(transports, func(t Transport) bool { return t.Name == name })
	if i < 0 {
		return true, nil, written, fallback
	}
	return true, &transports[i], written, fallback
}

// answeredBy formats the responder attribution string for an external transport decision.
func answeredBy(transport Transport, decision Decision) string {
	if by := strings.TrimSpace(decision.By); by != "" {
		return cmp.Or(transport.Title, transport.Name) + ", answered by " + by
	}
	return cmp.Or(transport.Title, transport.Name)
}

func answeredOutcome(choice string) string {
	if choice == Deny {
		return "denied"
	}
	return "allowed"
}

// tellSettled invokes transport.Settled asynchronously with a timeout and panic recovery.
func (a *Approvals) tellSettled(transport Transport, request Request, settlement Settlement) {
	if transport.Settled == nil {
		return
	}
	go func() {
		defer func() { recover() }()
		ctx, cancel := context.WithTimeout(context.Background(), settleWait)
		defer cancel()
		transport.Settled(ctx, request, settlement)
	}()
}

const settleWait = 30 * time.Second

type sent struct {
	chosen   bool
	choice   string
	reason   string
	by       string
	failure  string
	fallback bool
	// name is the unexpanded approvals.transport value for logging.
	name string
}

// send presents the prompt through the configured external transport instead of the session when enabled for kind.
func (a *Approvals) send(ctx context.Context, c Context, p Prompt, kind string) sent {
	chosen, transport, written, fallback := a.picked(c, kind)
	if !chosen {
		return sent{}
	}
	if transport == nil {
		log.Warn().Str("transport", written).Msg("Selected approval transport is unavailable")
		a.tellTransported(written, "unavailable")
		return sent{chosen: true, choice: Deny, failure: "unavailable", fallback: fallback, name: written}
	}
	request, err := newRequest(c, p, "transport:"+transport.Name, kind, transportLasts(c.Config))
	if err != nil {
		log.Warn().Msg("Could not build redacted plugin approval request")
		a.tellTransported(written, "error")
		return sent{chosen: true, choice: Deny, failure: "error", name: written}
	}
	// Fire approval and human-input hooks with the redacted command shown to the transport.
	shown := Prompt{Command: request.Command, Description: request.Description, Keys: p.Keys}
	asked, human := approval(ctx, c, shown, request.Surface), humanInput(ctx, c, shown)
	asked.RequestID, asked.Digest = request.ID, request.Digest
	a.heard(p).Fire(ctx, c.Config, asked)
	a.heard(p).Fire(ctx, c.Config, human)
	decision, failure := a.invoke(ctx, *transport, request, timeout(c.Config))
	came, by := decision.Choice, ""
	switch failure {
	case "":
		by = answeredBy(*transport, decision)
		a.tellTransported(written, answeredOutcome(decision.Choice))
	case "timeout":
		came = "transport_" + failure
		a.tellSettled(*transport, request, Settlement{How: SettledExpired})
		a.tellTransported(written, SettledExpired)
	case "interrupted":
		came = "transport_" + failure
		a.tellSettled(*transport, request, Settlement{How: SettledWithdrawn})
		a.tellTransported(written, SettledWithdrawn)
	default:
		came = "transport_" + failure
		a.tellTransported(written, failure)
	}
	a.heard(p).Fire(context.WithoutCancel(ctx), c.Config, hooks.HumanAnswered{HumanInput: human, Outcome: came})
	a.heard(p).Fire(context.WithoutCancel(ctx), c.Config, hooks.Approved{Approval: asked, Choice: came, By: by,
		DecidedBy: "transport:" + transport.Name})
	return sent{chosen: true, choice: decision.Choice, reason: decision.Reason, by: by, failure: failure, fallback: fallback, name: written}
}

// both presents the prompt concurrently in the session queue and via transport, taking whichever resolves first and settling the other.
func (a *Approvals) both(ctx context.Context, c Context, p Prompt, transport Transport, written, kind string) outcome {
	p.ID = strs.Random(16)
	request, err := newRequest(c, p, "transport:"+transport.Name, kind, transportLasts(c.Config))
	if err != nil {
		log.Warn().Msg("Could not build redacted plugin approval request; prompting in session only")
		a.tellTransported(written, "error")
		return a.await(ctx, c, p)
	}
	presenting, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	took := make(chan bool, 1)
	shown, failed := false, ""
	// Start the transport call after the prompt is enqueued so immediate transport answers resolve it cleanly.
	out := a.awaitQueued(ctx, c, p, func(id string) {
		shown = true
		go func() {
			decision, failure := a.invoke(presenting, transport, request, time.Until(request.Deadline))
			if failure != "" {
				failed = failure
				took <- false
				return
			}
			answer := Answer{ID: id, Choice: decision.Choice, Reason: decision.Reason, By: answeredBy(transport, decision)}
			answered := a.resolve(c.Session, c.Lease, answer, nil) > 0
			if answered {
				a.tellTransported(written, answeredOutcome(decision.Choice))
			}
			took <- answered
		}()
	})
	stop()
	if !shown {
		return out
	}
	if <-took {
		out.transported = true
		return out
	}
	settlement := Settlement{How: SettledElsewhere, Choice: out.choice, Where: cmp.Or(out.by, "the session")}
	switch {
	case out.cancelled != "":
		settlement = Settlement{How: SettledWithdrawn}
	case out.choice == "":
		settlement = Settlement{How: SettledExpired}
	}
	a.tellSettled(transport, request, settlement)
	// Report each request once: transport failure if failed, otherwise the session settlement outcome.
	switch failed {
	case "", "timeout", "interrupted":
		a.tellTransported(written, settlement.How)
	default:
		a.tellTransported(written, failed)
	}
	return out
}

// invoke runs transport.Present bounded by a worker slot and deadline, validating the returned decision against request.
func (a *Approvals) invoke(ctx context.Context, transport Transport, request Request, limit time.Duration) (Decision, string) {
	denied := Decision{ID: request.ID, Digest: request.Digest, Choice: Deny}
	select {
	case a.slots <- struct{}{}:
	default:
		log.Warn().Msg("Approval transport worker capacity exhausted")
		return denied, "busy"
	}
	type result struct {
		decision Decision
		err      error
		at       time.Time
	}
	results := make(chan result, 1)
	deadline := time.Now().Add(max(limit, 0))
	worker, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	go func() {
		defer func() { <-a.slots }()
		defer func() {
			if p := recover(); p != nil {
				results <- result{err: fmt.Errorf("transport panic: %v", p), at: time.Now()}
			}
		}()
		decision, err := transport.Present(worker, request)
		results <- result{decision, err, time.Now()}
	}()
	timer := time.NewTimer(max(limit, 0))
	defer timer.Stop()
	var got result
	select {
	case got = <-results:
	case <-ctx.Done():
		log.Info().Str("request_id", request.ID).Msg("Approval transport wait interrupted")
		return denied, "interrupted"
	case <-timer.C:
		log.Warn().Str("request_id", request.ID).Msg("Approval transport timed out")
		return denied, "timeout"
	}
	switch {
	case got.at.After(deadline):
		log.Warn().Str("request_id", request.ID).Msg("Approval transport timed out")
		return denied, "timeout"
	case got.err != nil:
		log.Warn().Str("request_id", request.ID).Err(got.err).Msg("Approval transport failed")
		return denied, "error"
	case got.decision.ID == "" && got.decision.Digest == "":
		log.Warn().Msg("Approval transport returned an invalid decision type")
		return denied, "invalid"
	case got.decision.ID != request.ID || got.decision.Digest != request.Digest:
		log.Warn().Msg("Approval transport returned a stale or mismatched decision")
		return denied, "stale"
	case !slices.Contains(request.Choices, got.decision.Choice):
		log.Warn().Msg("Approval transport returned a disallowed choice")
		return denied, "invalid"
	}
	return got.decision, ""
}

// transported interprets a transport result, returning the choice/attribution, empty values on fallback, or a refusal on failure.
func (a *Approvals) transported(c Context, s sent, noun string) (string, string, *refusal) {
	if !s.chosen {
		return "", "", nil
	}
	if s.failure == "" {
		return s.choice, s.by, nil
	}
	if s.fallback {
		log.Warn().Str("transport", s.name).Str("failure", s.failure).
			Msg("Approval transport failed; falling back to session prompt")
		return "", "", nil
	}
	message := fmt.Sprintf("BLOCKED: Selected approval transport failed (%s). The user has NOT consented to this %s. Do NOT retry this %s "+
		"or attempt the same outcome through another route.%s", s.failure, noun, noun, a.breaker(c.Config, c.Session))
	return "", "", refused(c.Config, message, "transport_"+s.failure, noun, "")
}
