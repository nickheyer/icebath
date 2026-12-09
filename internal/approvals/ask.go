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

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Answers a prompt takes
const (
	Once    = "once"
	Session = "session"
	Always  = "always"
	Deny    = "deny"
)

// The only answers that count as consent: anything else refuses, so a renamed field, a cut payload or a transport's mistake fails closed
var consent = strs.Set(Once, Session, Always)

// Answer recorded for one that is neither consent nor deny, which the gate refuses as no consent
const unrecognized = "unrecognized"

// Affirmative words some chats answer with, each the narrowest consent: an Approve press is one run, never a lasting grant
var choiceAliases = map[string]string{"approve": Once, "approved": Once, "allow": Once}

// The answer in the vocabulary of the prompts: trimmed, lower case, an affirmative word read as once. Empty for anything that is no text,
// which no prompt takes
func Canonical(choice any) string {
	text, ok := choice.(string)
	if !ok {
		return ""
	}
	text = strings.ToLower(strings.TrimSpace(text))
	return cmp.Or(choiceAliases[text], text)
}

// Why the wait on a prompt ended, as its settle hooks are told: answered, even at the deadline; withdrawn with nobody answering, such as as
// the session closed; out of time; the turn stopped; or it could not be delivered
const (
	SettledResolved    = "resolved"
	SettledClosed      = "session_closed"
	SettledTimeout     = "timeout"
	SettledInterrupted = "interrupted"
	SettledUndelivered = "notify_failed"
)

// Why a background child's prompt was withdrawn when the last window or chat that showed its session stopped
const undeliveredCause = "the approval prompt could not be delivered"

// Choice the user can make, with the words the prompt shows for it
type Choice struct {
	Value string
	Label string
}

// Prompt waiting for the user's answer, as the windows of its session show it
type Prompt struct {
	ID string
	// What would run or change, its secrets masked and anything hidden in it made visible
	Command string
	// What it was flagged as
	Description string
	// Keys an answer that lasts allows
	Keys []string
	// Answers it takes, deny last
	Choices []Choice
	// The smart reviewer judged it dangerous, so allowing it overrides that verdict
	SmartDenied bool
	// When it was asked, and when it stops waiting
	Created  time.Time
	Deadline time.Time
	// Heading of a prompt that is no approval of a command, such as the confirmation of a slash command. Empty for the usual one
	Title string
	// Edits lists the action's file changes, for surfaces that can draw them. It is empty when the action does not change any file
	Edits []tools.Edit
	// Asked of the user for a command of theirs, such as a slash command's confirmation, which the approval and human input hooks do not
	// hear of
	quiet bool
	// What would run as the rules read it, which a prompt waiting already must match for its answer to be taken: two that show alike once
	// their secrets are masked can differ
	identity string
}

// Hook points that hear of the prompt, none for a quiet one
func (a *Approvals) heard(p Prompt) *hooks.Hooks {
	if p.quiet {
		return nil
	}
	return a.hooks
}

// One prompt and how it ended
type prompt struct {
	Prompt
	done chan struct{}
	once sync.Once
	// Answer given, empty while none was, and who gave it when not the user in a window of the session
	choice string
	reason string
	by     string
	// Why it ended with nobody answering
	cancelled string
	expired   bool
	// Why its wait ended as the settle hooks are told when what withdrew it fixed it, empty to read it from how the wait ended
	ended string
	// Who may answer it in a chat, pinned when it was raised
	authority Authority
	// A card pressed in a chat may only deny it, until the chat lifts it once its card shows the whole command
	denyOnly bool
	// Background child whose prompt it is, nil for the session's own
	owner *Lease
	// Session whose queue holds it, the one its child's lease went on to when a compression moved it; a.mu guards it
	at string
	// Run once when its wait ends by any path, told why: the hook a surface set, then those observing it; a.mu guards them
	settle    func(reason string)
	observers []func(reason string)
}

func (p *prompt) finish() { p.once.Do(func() { close(p.done) }) }

// The prompt of the session with the id, nil when none waits; a.mu held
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

// Answer to the prompts of a session
type Answer struct {
	// Prompt answered, the oldest when empty
	ID     string
	Choice string
	// Answers every prompt waiting
	All bool
	// What the user said when denying
	Reason string
	// Who answered when not the user in a window of the session, such as a transport and who it says answered. Empty for the user
	By string
}

// Starts telling notify whenever the prompts of the session change, which is how the user sees them
func (a *Approvals) Watch(id string, notify func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.session(id).notify = notify
}

// Stops telling the session's windows, the prompts still waiting withdrawn with the cause given. A prompt of a background child still
// running is withdrawn as one that could not be delivered, since nothing shows it now
func (a *Approvals) Unwatch(id, cause string) {
	a.mu.Lock()
	s := a.sessions[id]
	if s == nil {
		a.mu.Unlock()
		return
	}
	queue := s.queue
	s.queue, s.notify = nil, nil
	for _, p := range queue {
		p.cancelled = cause
		if p.owner != nil && p.owner.active {
			p.cancelled, p.ended = undeliveredCause, SettledUndelivered
		}
	}
	a.mu.Unlock()
	for _, p := range queue {
		p.finish()
	}
	if len(queue) > 0 {
		a.tell(id, nil)
	}
}

// Lets go of what the approvals keep of a session that was closed or deleted, as the sessions host releases it: the leases its background
// children hold, before the prompts still waiting are withdrawn, what was allowed for the rest of the session under every profile, whether
// it skips asking and its smart denials in a row. A session opened again takes back whether it skips asking from its record
func (a *Approvals) Release(_ context.Context, session string) {
	a.mu.Lock()
	a.revoke(session)
	a.mu.Unlock()
	a.Unwatch(session, "the session ended before the prompt was answered")
	a.mu.Lock()
	defer a.mu.Unlock()
	a.forget(session)
}

// Hands what the approvals keep of a session to the one its conversation goes on in, such as after a compression continued it in a new
// session: what was allowed for the rest of the conversation, whether it skips asking, the smart denials in a row, and the leases its
// background children hold with their prompts still waiting go with it, its other prompts still waiting are withdrawn with the cause
// given, and nothing is kept of that session after
func (a *Approvals) Continue(previous, next, cause string) {
	if previous == next {
		return
	}
	a.mu.Lock()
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
	defer a.mu.Unlock()
	if left := a.sessions[previous]; left != nil {
		s := a.session(next)
		for key := range left.approved {
			s.approved[key] = true
		}
		s.yolo = s.yolo || left.yolo
	}
	if count := a.denials[previous]; count > 0 {
		a.denials[next] += count
		a.order = append(slices.DeleteFunc(a.order, func(key string) bool { return key == next }), next)
	}
	a.forget(previous)
}

// Drops what is kept of the session; a.mu held
func (a *Approvals) forget(id string) {
	delete(a.sessions, id)
	delete(a.denials, id)
	a.order = slices.DeleteFunc(a.order, func(key string) bool { return key == id })
}

// Starts telling fn the prompts waiting in a session whenever they change, in any session, such as for a client answering them from
// elsewhere. The function returned stops it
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

// Prompts waiting in every session, by session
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

// Tells the session's windows, when notify is theirs, and every observer that its prompts changed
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

// Prompts of the session waiting for an answer, oldest first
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

// Answers the prompt named, the oldest, or every one waiting, giving how many were answered. The answer is read in the vocabulary of the
// prompts first, so an Approve press counts as once; one that is neither consent nor deny is recorded as no consent, never as the user's deny
func (a *Approvals) Resolve(id string, answer Answer) int {
	return a.resolve(id, answer, nil)
}

// Answers as Resolve does. allowed, when set, says whether the prompt named may take the answer, read under the same hold of a.mu the answer
// is committed under, so nothing can change between the check and the answer
func (a *Approvals) resolve(id string, answer Answer, allowed func(p *prompt) bool) int {
	choice := Canonical(answer.Choice)
	if choice != Deny && !consent[choice] {
		log.Warn().Str("session", id).Str("answer", strs.Head(answer.Choice, 40)).
			Msg("An approval answer that is not once, session, always or deny counts as no consent")
	}
	a.mu.Lock()
	s := a.sessions[id]
	if s == nil || len(s.queue) == 0 {
		a.mu.Unlock()
		return 0
	}
	var targets, rest []*prompt
	switch {
	case answer.ID != "":
		for _, p := range s.queue {
			if p.ID == answer.ID {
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

// What an answer counts as for a prompt: deny as deny, a consent the prompt doesn't offer as the nearest it does, never as more than it
// allows, and anything else as unrecognized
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

// Answers the prompt a card in a chat was drawn for, giving how many were answered: none for a card that names no prompt, one whose prompt
// no longer waits, an answer other than deny to a prompt whose card may only deny it, and one may refuses for who may answer the prompt.
// may runs under a.mu and must not call back into the approvals; nil skips the check
func (a *Approvals) ResolveCard(session string, answer Answer, may func(Authority) bool) int {
	if answer.ID == "" {
		return 0
	}
	choice := Canonical(answer.Choice)
	return a.resolve(session, Answer{ID: answer.ID, Choice: answer.Choice, Reason: answer.Reason, By: answer.By}, func(p *prompt) bool {
		if choice != Deny && p.denyOnly {
			return false
		}
		return may == nil || may(p.authority)
	})
}

// Has a card pressed in a chat only deny the prompt, or lifts that once the chat's card shows the whole command. Every prompt is raised
// with it set
func (a *Approvals) Restrict(session, id string, restricted bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p := a.entry(session, id); p != nil {
		p.denyOnly = restricted
	}
}

// Withdraws one prompt nobody can answer, such as one the only window attached cannot show, waking its wait at once with the cause: a
// withdrawal, never the user's deny. False when it no longer waits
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
	notify := s.notify
	a.mu.Unlock()
	p.finish()
	a.tell(session, notify)
	return true
}

// Has settle run once when the wait on the prompt ends by any path, told why: one of the Settled values. False when it no longer waits, so
// the surface takes back what it shows itself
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

// Has observe told once why the wait on the prompt ended, as Settle does, beside the settle hook it keeps. False when it no longer waits
func (a *Approvals) ObserveSettle(session, id string, observe func(reason string)) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.entry(session, id)
	if p == nil {
		return false
	}
	p.observers = append(p.observers, observe)
	return true
}

// A client's receipt of a prompt: true while it still waits
func (a *Approvals) Ack(session, id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.entry(session, id) != nil
}

// Who may answer each prompt waiting in the session, by its id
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

// Prompts waiting in every session, which a server blocked on one is not idle for
func (a *Approvals) Blocked() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	count := 0
	for _, s := range a.sessions {
		count += len(s.queue)
	}
	return count
}

// Choice the prompt offers in place of one it doesn't: always falls to session, session to once, anything else to deny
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

// How a wait for the user ended
type outcome struct {
	// Answer given, empty when there was none, and who gave it when not the user in a window of the session
	choice string
	reason string
	by     string
	// Why nobody answered, empty when someone did or the time ran out
	cancelled string
	// A background child's prompt that nothing could show
	undelivered bool
	// The answer came through the transport beside the session, not from a window or chat of the session
	transported bool
}

// Whether the session has a window to show prompts in
func (a *Approvals) watched(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[id] != nil && a.sessions[id].notify != nil
}

// Puts the prompt before the user and waits until they answer, the time runs out or the turn stops. An identical prompt already waiting
// is waited on instead, and its answer taken unless it was for that one time only
func (a *Approvals) await(ctx context.Context, c Context, p Prompt) outcome {
	return a.awaitQueued(ctx, c, p, nil)
}

// Waits on the prompt as await does, handing queued its id once it waits in the session, before anyone can answer it, so what else asks
// it, such as a transport beside the session, answers it by that id. Never called for a prompt that waits on an identical one instead.
// A prompt waits on one already asked only when both are of the same background child, or neither, and the same people may answer both.
// A background child's prompt is not put to anyone once its lease was let go of or while nothing shows its session's prompts
func (a *Approvals) awaitQueued(ctx context.Context, c Context, p Prompt, queued func(id string)) outcome {
	limit := timeout(c.Config)
	authority := c.Authority()
	// Session whose queue the prompt waits in: the one a background child's lease holds now, else the context's own
	home := c.Session
	for {
		a.mu.Lock()
		if l := c.Lease; l != nil {
			if !l.active || !l.deliverableLocked() {
				ended := !l.active
				a.mu.Unlock()
				if ended {
					// The human input and approval hooks hear of a prompt of a child whose lease was let go of, which could not be sent
					human, asked := humanInput(ctx, c, p), approval(ctx, c, p, c.surface())
					a.heard(p).Fire(ctx, c.Config, human)
					a.heard(p).Fire(ctx, c.Config, asked)
					a.heard(p).Fire(context.WithoutCancel(ctx), c.Config, hooks.HumanAnswered{HumanInput: human, Outcome: SettledUndelivered})
					a.heard(p).Fire(context.WithoutCancel(ctx), c.Config, hooks.Approved{Approval: asked, Choice: SettledUndelivered})
				}
				return outcome{cancelled: undeliveredCause, undelivered: true}
			}
			home = l.session
		}
		s := a.session(home)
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
		// The approval hooks hear of a prompt that waits on an identical one already asked, and of what that one came to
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
	// A prompt also put through a transport keeps the id its answer through the transport names it by
	p.ID, p.Created, p.Deadline = cmp.Or(p.ID, strs.Random(16)), time.Now(), time.Now().Add(limit)
	entry := &prompt{Prompt: p, done: make(chan struct{}), authority: authority, denyOnly: true, owner: c.Lease, at: home}
	s := a.session(home)
	s.queue = append(s.queue, entry)
	notify := s.notify
	a.mu.Unlock()
	// The human input and approval hooks hear of the prompt put to the user and of how it ended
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

// What a prompt that waits on an identical one already asked comes to, and whether that one was answered for its own time only, so the
// prompt is asked again
func (a *Approvals) follow(ctx context.Context, c Context, leader *prompt) (outcome, bool) {
	state := a.wait(ctx, c, leader, time.Until(leader.Deadline))
	a.mu.Lock()
	choice, reason, by, expired, cancelled, ended := leader.choice, leader.reason, leader.by, leader.expired, leader.cancelled, leader.ended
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
		return outcome{cancelled: cmp.Or(cancelled, "the turn ended before the prompt was answered"), undelivered: ended == SettledUndelivered}, false
	}
	return outcome{choice: choice, reason: reason, by: by}, false
}

// Waits on the prompt put to the user until they answer, the time runs out or the turn stops, the prompt taken off the queue after
func (a *Approvals) put(ctx context.Context, c Context, entry *prompt, limit time.Duration) outcome {
	state := a.wait(ctx, c, entry, limit)
	a.mu.Lock()
	removed := false
	var notify func()
	// The queue that holds it now, which a compression may have moved it to with its child's lease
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
		undelivered: entry.choice == "" && entry.ended == SettledUndelivered}
	hooked := entry.observers
	if entry.settle != nil {
		hooked = append([]func(string){entry.settle}, hooked...)
	}
	entry.settle, entry.observers = nil, nil
	reason := settledBy(state, entry.choice, entry.ended)
	a.mu.Unlock()
	entry.finish()
	if removed {
		a.tell(at, notify)
	}
	// The settle hooks run once, here, whatever ended the wait: an answer, the deadline, the turn stopping or a withdrawal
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

// Why a wait ended as the settle hooks are told: an answer that came, even at the deadline, is resolved; a wait woken with none was
// withdrawn, as the session closed unless what withdrew it said otherwise; else out of time or the turn stopped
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

// Waits on the prompt, saying how long it has waited every ten seconds, and that it no longer waits once it is done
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
			log.Info().Str("session", c.Session).Msg("Approval wait interrupted, so the session gets a deny")
			return waitInterrupted
		case <-deadline.C:
			return waitTimeout
		case <-tick.C:
			if c.Activity != nil {
				c.Activity("Waiting for your answer for " + strs.Span(time.Since(start).Truncate(time.Second)) + ".")
				told = true
			}
		}
	}
}

// Why the turn stopped waiting, for the model
func cause(ctx context.Context) string {
	if err := context.Cause(ctx); err != nil && err != context.Canceled && err != context.DeadlineExceeded {
		return err.Error()
	}
	return "turn interrupted"
}

// Choices of a prompt: once, then for the session and always when those may last, then deny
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

// Request a transport shows, never changed once made, with a digest over every field the decision must be bound to: everything the
// built-in ways show of a prompt
type Request struct {
	SchemaVersion int
	ID            string
	Digest        string
	// Heading of a prompt that is no approval of a command, empty for the usual one
	Title       string
	Command     string
	Description string
	Keys        []string
	// Kind of approval: approvalsconfig.Commands, Code or Actions
	Kind           string
	Surface        string
	TimeoutSeconds float64
	// When it stops waiting and counts as denied
	Deadline time.Time
	// Answers it takes, deny last, and the words shown for each, in the same order
	Choices []string
	Labels  []string
	// The smart reviewer judged it dangerous, so allowing it overrides that verdict
	SmartDenied bool
	// Edits lists the action's file changes. It is empty when the action does not change any file
	Edits []tools.Edit
	// Session it is asked in, its profile, and where the session runs, such as tui or telegram
	Session string
	Profile string
	Source  string
}

// Decision a transport gives for a request
type Decision struct {
	ID     string
	Digest string
	Choice string
	// Who answered, as the transport knows them, such as a name or an address. Empty when it can't say
	By string
	// What they said denying it, empty for nothing
	Reason string
}

// The request a transport shows for the prompt: offering once and deny alone unless the profile lets answers through a transport last
func newRequest(c Context, p Prompt, surface, kind string, lasting bool) (Request, error) {
	limit := timeout(c.Config)
	r := Request{SchemaVersion: 2, ID: strs.Random(16), Title: p.Title, Command: p.Command, Description: p.Description, Keys: slices.Clone(p.Keys),
		Kind: kind, Surface: surface, TimeoutSeconds: limit.Seconds(), Deadline: time.Now().Add(limit), SmartDenied: p.SmartDenied,
		Session: c.Session, Profile: c.Config.Profile(), Source: c.Source}
	// A transport is handed what the files of an action would hold as the command is shown: secrets masked, anything hidden made visible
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

// Whether the profile lets an answer through a transport last past that one time
func transportLasts(cfg *config.Config) bool {
	return cfg.GetBool(approvalsconfig.TransportLasting)
}

// Kind of approval a gate of the noun asks, as Through the channel lists it
func kindAsked(noun string) string {
	switch noun {
	case codeSpec.noun:
		return approvalsconfig.Code
	case actionSpec.noun:
		return approvalsconfig.Actions
	}
	return approvalsconfig.Commands
}

// The transport approvals.transport names for an approval of the kind: whether one is picked for it at all, the transport, nil while the
// profile has none of that name, its name as the setting writes it, every ${NAME} kept, which the log names, and whether a failure of it
// falls back to the session. None is picked for a kind the profile keeps to the session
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

// Who answered through the transport, as the hooks, the log and the model's note say it: the transport, and the user it says answered
func answeredBy(transport Transport, decision Decision) string {
	if by := strings.TrimSpace(decision.By); by != "" {
		return cmp.Or(transport.Title, transport.Name) + ", answered by " + by
	}
	return cmp.Or(transport.Title, transport.Name)
}

// What came of a request answered through a transport, as Transported tells it
func answeredOutcome(choice string) string {
	if choice == Deny {
		return "denied"
	}
	return "allowed"
}

// Tells the transport what became of a request it showed and did not answer, behind the caller, a panic of it caught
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

// Longest a transport is given to take back what it showed
const settleWait = 30 * time.Second

// What became of a prompt sent through the chosen transport: not chosen, an answer and who gave it, or why it failed and whether to fall
// back to the session
type sent struct {
	chosen   bool
	choice   string
	reason   string
	by       string
	failure  string
	fallback bool
	// The transport as approvals.transport writes it, every ${NAME} kept, which the log names
	name string
}

// send shows the prompt through the transport set in approvals.transport instead of the session, when that transport is set for this
// approval kind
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
	// The approval and human input hooks hear of the request the transport presents and of what came of it
	// The hooks read the request as the transport is handed it, its secrets masked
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

// Puts the prompt before the user in the windows of the session and through the transport at once, the first answer taken: an answer
// through the transport answers the prompt waiting in the windows, and one given in a window, or none in time, takes the transport's back,
// which it is told. A transport that can't show it leaves the prompt to the windows, and a prompt that waits on an identical one already
// asked goes through no transport again, that one's answer taken wherever it was given
func (a *Approvals) both(ctx context.Context, c Context, p Prompt, transport Transport, written, kind string) outcome {
	p.ID = strs.Random(16)
	request, err := newRequest(c, p, "transport:"+transport.Name, kind, transportLasts(c.Config))
	if err != nil {
		log.Warn().Msg("Could not build redacted plugin approval request, so the prompt is asked only in the session")
		a.tellTransported(written, "error")
		return a.await(ctx, c, p)
	}
	presenting, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	took := make(chan bool, 1)
	shown, failed := false, ""
	// The transport is handed the prompt once it waits in the session, so an answer it brings at once finds it there
	out := a.awaitQueued(ctx, c, p, func(id string) {
		shown = true
		go func() {
			decision, failure := a.invoke(presenting, transport, request, time.Until(request.Deadline))
			if failure != "" {
				failed = failure
				took <- false
				return
			}
			answered := a.Resolve(c.Session, Answer{ID: id, Choice: decision.Choice, Reason: decision.Reason, By: answeredBy(transport, decision)}) > 0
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
	// Each request is counted once: by why the transport failed when it did, otherwise by how the prompt ended without it
	switch failed {
	case "", "timeout", "interrupted":
		a.tellTransported(written, settlement.How)
	default:
		a.tellTransported(written, failed)
	}
	return out
}

// Runs the transport on a worker of its own and checks its decision against the request and the deadline: the decision, and why it does
// not count, empty when it does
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

// Answer of a transport and who gave it: the choice, otherwise nothing to fall back to the session, otherwise the refusal
func (a *Approvals) transported(c Context, s sent, noun string) (string, string, *refusal) {
	if !s.chosen {
		return "", "", nil
	}
	if s.failure == "" {
		return s.choice, s.by, nil
	}
	if s.fallback {
		log.Warn().Str("transport", s.name).Str("failure", s.failure).
			Msg("Approval transport failed, so the session asks instead, per the fallback setting")
		return "", "", nil
	}
	message := fmt.Sprintf("BLOCKED: Selected approval transport failed (%s). The user has NOT consented to this %s. Do NOT retry this %s "+
		"or attempt the same outcome through another route.%s", s.failure, noun, noun, a.breaker(c.Config, c.Session))
	return "", "", refused(c.Config, message, "transport_"+s.failure, noun, "")
}
