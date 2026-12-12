package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// origin identifies the source of a mid-turn steer.
type origin int

const (
	// User steer for main agent or subagents.
	fromPerson origin = iota
	// Parent agent steer for a subagent.
	fromParent
	// Internal system notice (e.g., idle warning).
	fromSystem
)

// steer holds a pending mid-turn guidance message or system notice.
type steer struct {
	// Sequence number shared with the queue (0 for non-user steers).
	seq  int
	text string
	// User-facing display text, falling back to text when empty.
	display string
	from    origin
	// Originated from voice mode.
	voice bool
	// User interrupted a spoken reply before this steer.
	cut bool
	// Ledger admission key for crash recovery.
	admission string
	// Chat platform message ID, if any.
	platform string
	// Sender attribution metadata.
	byline
	// Target subagent for single-subagent steers (nil broadcasts to all).
	to *child
	// Child subagents that received this steer and names of those that read it.
	sent    []*child
	reached []string
	// True if retracted by the user before delivery.
	dropped bool
	// Parent steer referenced by a subagent copy (nil on root steers).
	of *steer
}

// steeredReply is the finish reason recorded on interim replies interrupted by steering.
const steeredReply = "steered"

// queued converts an undelivered user steer back into a queued turn message.
func (s *steer) queued(asker approvals.Asker) queued {
	q := queued{text: s.words(), display: s.display, voice: s.voice, admission: s.admission, seq: s.seq, platform: s.platform, asker: asker,
		byline: s.byline}
	if s.cut {
		q.display = cmp.Or(s.display, s.text)
	}
	return q
}

// words returns the steer text prefixed with speech-interruption context if applicable.
func (s *steer) words() string {
	if s.cut {
		return speechInterrupted + "\n\n" + s.text
	}
	return s.text
}

// next increments and returns the next queue sequence number (r.mu held).
func (r *run) next() int {
	r.seq++
	return r.seq
}

// pendingID formats seq as a queue item ID.
func pendingID(seq int) string { return strconv.Itoa(seq) }

// push appends q to r.queue, assigning a sequence number if needed (r.mu held).
func (r *run) push(q queued) {
	if q.seq == 0 {
		q.seq = r.next()
	}
	if q.ticket != nil {
		q.ticket.owner.Store(r)
	}
	r.queue = append(r.queue, q)
	r.queuedBehind(q)
}

// place inserts q into r.queue ordered by sequence number (r.mu held).
func (r *run) place(q queued) {
	defer r.queuedBehind(q)
	if q.ticket != nil {
		q.ticket.owner.Store(r)
	}
	at := slices.IndexFunc(r.queue, func(other queued) bool { return other.seq > q.seq })
	if at < 0 {
		r.queue = append(r.queue, q)
		return
	}
	r.queue = slices.Insert(r.queue, at, q)
}

// goes reports whether q is eligible to start a turn now (r.mu held).
func (r *run) goes(q queued) bool {
	return !q.late && (r.held == "" || r.heldOn == "" && !q.mine())
}

// ready reports whether the run has a runnable turn (r.mu held).
func (r *run) ready() bool {
	return r.runnable()
}

// holding reports whether any items blocked by the active queue hold remain (r.mu held).
func (r *run) holding() bool {
	if r.heldOn != "" {
		return len(r.queue) > 0
	}
	return slices.ContainsFunc(r.queue, queued.mine)
}

// unhold clears the queue hold once no held items remain (r.mu held).
func (r *run) unhold() {
	if r.held != "" && !r.holding() {
		r.held, r.heldOn = "", ""
	}
}

// kick starts a turn if the run is idle and ready (r.mu held).
func (a *Agent) kick(r *run) error {
	if r.busy || !r.ready() {
		return nil
	}
	return a.start(r)
}

// holdQueue places a queue hold for reason (and optional exhausted provider) if held items exist (r.mu held).
func (r *run) holdQueue(reason, provider string) {
	if r.heldOn != "" && provider == "" {
		return
	}
	r.held, r.heldOn = reason, provider
	r.unhold()
	r.publishQueue()
}

// release clears queue holds and releases late background results for dispatch (r.mu held).
func (r *run) release() {
	freed := r.held != ""
	for i := range r.queue {
		if r.queue[i].late {
			r.queue[i].late, freed = false, true
		}
	}
	if !freed {
		return
	}
	r.held, r.heldOn = "", ""
	r.publishQueue()
}

// heldWhy returns the active queue hold reason, or heldLate if a late result is waiting (r.mu held).
func (r *run) heldWhy() string {
	if r.held == "" && slices.ContainsFunc(r.queue, func(q queued) bool { return q.late }) {
		return heldLate
	}
	return r.held
}

// named returns a single-line summary of the subagent's goal.
func (c *child) named() string {
	return strs.Line(c.goal)
}

// under reports whether c is a descendant of r in the spawn tree.
func (c *child) under(r *run) bool {
	parent := c.parent
	for range treeHops {
		if parent == nil {
			return false
		}
		if parent == r {
			return true
		}
		if parent.child == nil {
			return false
		}
		parent = parent.child.parent
	}
	return false
}

// steerAll queues a user steer for the active turn and propagates it to owned child subagents.
func (a *Agent) steerAll(ctx context.Context, r *run, text string, voice bool, platform, sender string, by byline) bool {
	r.mu.Lock()
	if !r.busy || r.child != nil || r.halt != "" {
		r.mu.Unlock()
		return false
	}
	// Attach speech-interruption context and preserve original chat display text.
	s := &steer{seq: r.next(), text: text, display: by.written, from: fromPerson, voice: voice, cut: r.cut, admission: a.admit(r, text, by),
		platform: platform, byline: by}
	r.cut = false
	r.steering = append(r.steering, s)
	r.joined(sender)
	// Yield long-running tools so the agent reads the steer sooner.
	r.yield.Store(true)
	r.publishQueue()
	r.mu.Unlock()
	// Refresh the automatic-speed idle timer on user input.
	a.present(r)
	for _, c := range a.owned(ctx, r.sessionID()) {
		a.share(r, s, c)
	}
	return true
}

// joined marks the turn as user-interactive and clears single-asker identity if sender differs (r.mu held).
func (r *run) joined(sender string) {
	// Unmute turns started unattended once a user message joins.
	r.unmute()
	// A turn an integration started stops waiting for the session's background work once a person's input joins it (forks.go).
	r.endWait()
	r.started = ""
	if r.asker.ID != sender {
		r.asker.ID, r.asker.Name = "", ""
	}
}

// steeredNote formats the user-facing notice for a delivered steer.
func steeredNote(text string) string {
	return agentlaunch.Steered + "“" + strs.Line(text) + "”."
}

// share propagates a root user steer to child c once.
func (a *Agent) share(top *run, s *steer, c *child) bool {
	top.mu.Lock()
	if s.to != nil || s.dropped || slices.Contains(s.sent, c) || !slices.Contains(top.steering, s) {
		top.mu.Unlock()
		return false
	}
	s.sent = append(s.sent, c)
	top.mu.Unlock()
	if c.take(&steer{from: fromPerson, of: s}) {
		return true
	}
	top.mu.Lock()
	s.sent = slices.DeleteFunc(s.sent, func(other *child) bool { return other == c })
	top.mu.Unlock()
	return false
}

// inherit propagates pending root steers to a newly started child subagent.
func (c *child) inherit() {
	top := c.root()
	top.mu.Lock()
	waiting := slices.Clone(top.steering)
	top.mu.Unlock()
	for _, s := range waiting {
		c.a.share(top, s, c)
	}
}

// take appends s to c's steer queue and signals yield, returning false if steering closed.
func (c *child) take(s *steer) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.steering {
		return false
	}
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	c.r.steering = append(c.r.steering, s)
	c.r.yield.Store(true)
	return true
}

// steerOne targets a user steer to a single running subagent.
func (a *Agent) steerOne(r *run, c *child, text string) (bool, string) {
	r.mu.Lock()
	s := &steer{seq: r.next(), text: text, from: fromPerson, to: c, admission: a.admit(r, text, byline{})}
	r.steering = append(r.steering, s)
	r.publishQueue()
	r.mu.Unlock()
	if c.take(&steer{from: fromPerson, of: s}) {
		// Subagents from the active turn bring the user into that turn. Detached subagents from finished turns do not.
		r.mu.Lock()
		if o := c.origin; o != nil && o.r == r && !o.ended {
			r.joined("")
		}
		r.mu.Unlock()
		return true, ""
	}
	r.mu.Lock()
	r.steering = slices.DeleteFunc(r.steering, func(other *steer) bool { return other == s })
	r.publishQueue()
	r.mu.Unlock()
	a.settleAdmission(r, s.admission)
	return false, "“" + c.named() + "” is finishing or has finished, so it takes no more messages."
}

// guided reports whether any non-dropped user or parent steer is pending for the next step.
func (r *run) guided() bool {
	r.mu.Lock()
	c := r.child
	waiting := slices.Clone(r.steering)
	if r.halt != "" {
		waiting = nil
	}
	r.mu.Unlock()
	for _, s := range waiting {
		switch {
		case c == nil && s.to != nil, s.from == fromSystem:
		case s.of == nil:
			return true
		default:
			top := c.root()
			top.mu.Lock()
			dropped := s.of.dropped
			top.mu.Unlock()
			if !dropped {
				return true
			}
		}
	}
	return false
}

// steered delivers pending steers for r and returns whether any messages were written.
func (a *Agent) steered(store sessions.Store, r *run) (bool, error) {
	delivered, err := a.deliverSteers(store, r)
	return err == nil && len(delivered) > 0, err
}

// deliverSteers drains pending steers, formats user/system messages, transfers admissions, and persists them.
func (a *Agent) deliverSteers(store sessions.Store, r *run) ([]*sessionsv1.Message, error) {
	r.mu.Lock()
	if r.halt != "" {
		r.mu.Unlock()
		return nil, nil
	}
	c := r.child
	var due []*steer
	r.steering = slices.DeleteFunc(r.steering, func(s *steer) bool {
		// Keep single-subagent user steers in the root queue until that subagent reads them.
		if c == nil && s.to != nil {
			return false
		}
		due = append(due, s)
		return true
	})
	if len(due) > 0 && c == nil {
		r.publishQueue()
	}
	r.mu.Unlock()
	if len(due) == 0 {
		return nil, nil
	}
	var typed, notes, system []string
	var shared []*child
	// Steers corresponding to the user message (including subagent copies) and internal system notices.
	var said, copies, quiet []*steer
	// Admission keys for user steers delivered directly to this agent.
	var inputs []string
	top := r
	if c != nil {
		top = c.root()
	}
	for _, s := range due {
		switch {
		case s.from == fromSystem:
			system, quiet = append(system, s.text), append(quiet, s)
		case s.of != nil:
			// Read the latest edited text from the root steer.
			top.mu.Lock()
			text, dropped, mine, input := s.of.text, s.of.dropped, s.of.to == c, s.of.admission
			for _, other := range s.of.sent {
				if other != c && other.under(r) {
					shared = append(shared, other)
				}
			}
			top.mu.Unlock()
			if dropped {
				continue
			}
			said, copies = append(said, s), append(copies, s)
			if mine {
				if input != "" {
					inputs = append(inputs, input)
				}
				typed = append(typed, "The user who started this session sent this to you:\n"+text)
			} else {
				typed = append(typed, "The user who started this session sent this to every agent working on it, the agent that delegated to "+
					"you included:\n"+text)
			}
		default:
			typed, said = append(typed, s.words()), append(said, s)
			if c == nil {
				if s.admission != "" {
					inputs = append(inputs, s.admission)
				}
				top.mu.Lock()
				shared = append(shared, s.sent...)
				top.mu.Unlock()
			}
		}
	}
	seen := map[*child]bool{}
	shared = slices.DeleteFunc(shared, func(other *child) bool {
		if seen[other] {
			return true
		}
		seen[other] = true
		return false
	})
	names := make([]string, len(shared))
	for i, other := range shared {
		names[i] = "“" + other.named() + "”"
	}
	var messages []*sessionsv1.Message
	// Steers corresponding to each message, restored on write failure.
	var covers [][]*steer
	if len(typed) > 0 {
		shown := strings.Join(typed, "\n\n")
		if c == nil {
			// Display the user's raw typed text in the session transcript.
			shown = strings.Join(texts(due), "\n\n")
		}
		sent := steerMarker(strings.Join(typed, "\n\n"))
		r.mu.Lock()
		refer := r.referring
		r.mu.Unlock()
		var attached []*sessionsv1.Attachment
		if c == nil && refer != nil {
			// Expand @-references from user steers, warning the user if oversized.
			added, kept, err := refer(strings.Join(referable(due), "\n\n"))
			if err != nil {
				a.tell(r, "⚠ "+err.Error())
			} else if added != "" {
				sent += "\n\n" + added
			}
			attached = kept
		}
		if len(shared) > 0 {
			notes = append(notes, "[System note: the subagents "+strs.And(names)+" running under you got this message too and act on it "+
				"themselves, so do not pass it on to them.]")
		}
		messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: shown,
			Sent: strings.Join(append([]string{sent}, notes...), "\n\n"), Display: "steer", PlatformId: platforms(said), Attachments: attached})
		covers = append(covers, said)
	}
	for i, text := range system {
		messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text, Display: "hidden"})
		covers = append(covers, quiet[i:i+1])
	}
	if len(messages) == 0 {
		return nil, nil
	}
	// Transfer steer admissions to the active turn claim before persisting messages.
	claim, passed := a.passSteers(store, top, inputs)
	// Mark transferred steers as delivered and settle non-transferred admissions.
	read := func() {
		if claim != nil {
			deliveredSteers(claim, passed)
		}
		if c == nil {
			for _, s := range said {
				if passed[s.admission] != "" {
					r.ledger.forget(s.admission)
					continue
				}
				a.settleAdmission(r, s.admission)
			}
			return
		}
		for _, s := range copies {
			c.reached(top, s.of, passed[s.of.admission] != "")
		}
	}
	for i, message := range messages {
		if err := a.append(store, r, message); err != nil {
			// Restore remaining steers and revert admissions if message persistence fails.
			if i == 0 && claim != nil {
				a.revertSteers(store, top, claim, passed)
			}
			var back []*steer
			for _, steers := range covers[i:] {
				back = append(back, steers...)
			}
			r.mu.Lock()
			r.steering = append(back, r.steering...)
			if c == nil {
				r.publishQueue()
			}
			r.mu.Unlock()
			if i > 0 && len(typed) > 0 {
				read()
			}
			return messages[:i], err
		}
	}
	log.Info().Str("session", r.sessionID()).Msgf("Delivered %s to agent at next step", strs.Count(len(due), "steer"))
	if len(typed) > 0 {
		read()
		if c == nil {
			r.mu.Lock()
			r.started = ""
			r.mu.Unlock()
		}
	}
	if c == nil && len(shared) > 0 {
		a.tell(r, "Also sent to "+strs.And(names)+".")
	}
	return messages, nil
}

// passSteers transitions admitted user steers into terminal steering under top's active turn claim.
func (a *Agent) passSteers(store sessions.Store, top *run, keys []string) (*turnClaim, map[string]string) {
	top.mu.Lock()
	c := top.claimed
	top.mu.Unlock()
	if c == nil || len(keys) == 0 {
		return nil, nil
	}
	// Wait for prior ledger admission writes to settle before reading row IDs.
	if err := top.ledger.settled(a.ctx); err != nil {
		return nil, nil
	}
	session := top.sessionID()
	passed := map[string]string{}
	for _, key := range keys {
		row, failure := rowOf(a.ctx, store, &top.ledger, session, key)
		if row == "" || failure != nil {
			continue
		}
		if _, _, err := store.Ledger().Steer(a.ctx, c.fence, row); err != nil {
			log.Debug().Str("session", session).Str("admission", row).Err(err).Msg("Failed to pass steer to active turn claim")
			continue
		}
		c.pass(row, false)
		passed[key] = row
	}
	return c, passed
}

// revertSteers returns passed steer rows to the queue when message delivery fails.
func (a *Agent) revertSteers(store sessions.Store, top *run, c *turnClaim, passed map[string]string) {
	for _, row := range passed {
		moved, err := store.Ledger().RevertSteer(a.ctx, c.fence, row)
		if err != nil || !moved {
			log.Debug().Str("session", top.sessionID()).Str("admission", row).Err(err).
				Msg("Failed to revert undelivered steer")
			continue
		}
		c.unpass(row)
	}
}

// deliveredSteers marks the transfers that passSteers passed to the claim as read by an agent of the turn.
func deliveredSteers(c *turnClaim, passed map[string]string) {
	for _, row := range passed {
		c.pass(row, true)
	}
}

// pass records row as a claim transfer and notes whether an agent in the turn read its text.
func (c *turnClaim) pass(row string, delivered bool) {
	c.passing.Lock()
	defer c.passing.Unlock()
	if c.transfers == nil {
		c.transfers = map[string]bool{}
	}
	c.transfers[row] = delivered
}

// unpass drops the row from the transfers of the claim, once the ledger queued its input again.
func (c *turnClaim) unpass(row string) {
	c.passing.Lock()
	defer c.passing.Unlock()
	delete(c.transfers, row)
}

// passed returns the claim's recorded transfers for settlement, or nil if no transfers were recorded.
func (c *turnClaim) passed() map[string]bool {
	c.passing.Lock()
	defer c.passing.Unlock()
	return maps.Clone(c.transfers)
}

// platforms joins chat platform message IDs from root user steers, one per line.
func platforms(steers []*steer) string {
	var out []string
	for _, s := range steers {
		if s.from == fromPerson && s.of == nil && s.platform != "" {
			out = append(out, s.platform)
		}
	}
	return strings.Join(out, "\n")
}

// texts returns the user-facing display text of root user steers.
func texts(steers []*steer) []string {
	out := make([]string, 0, len(steers))
	for _, s := range steers {
		if s.from == fromPerson && s.of == nil {
			out = append(out, cmp.Or(s.display, s.text))
		}
	}
	return out
}

// referable returns the user-typed text eligible for @-reference expansion.
func referable(steers []*steer) []string {
	out := make([]string, 0, len(steers))
	for _, s := range steers {
		switch {
		case s.from != fromPerson || s.of != nil:
		case !s.chat:
			out = append(out, cmp.Or(s.display, s.text))
		case s.typed != "":
			out = append(out, s.typed)
		}
	}
	return out
}

// reached records that subagent c consumed a steer and updates the queue or settles admissions.
func (c *child) reached(top *run, s *steer, passed bool) {
	top.mu.Lock()
	defer top.mu.Unlock()
	s.reached = append(s.reached, c.named())
	if s.to != c {
		if slices.Contains(top.steering, s) {
			top.publishQueue()
		}
		return
	}
	top.steering = slices.DeleteFunc(top.steering, func(other *steer) bool { return other == s })
	if passed {
		top.ledger.forget(s.admission)
	} else {
		c.a.settleAdmission(top, s.admission)
	}
	top.publishQueue()
	c.a.notify(top, "“"+c.named()+"” read your message: “"+strs.Line(s.text)+"”.")
}

// missed promotes a steer intended for a finished subagent to the root agent or next turn.
func (c *child) missed(s *steer) {
	top := c.root()
	top.mu.Lock()
	defer top.mu.Unlock()
	if !slices.Contains(top.steering, s) || s.dropped {
		return
	}
	s.to = nil
	if top.busy {
		top.publishQueue()
		c.a.notify(top, "“"+c.named()+"” finished before it read your message, so the agent reads it at its next step.")
		return
	}
	top.steering = slices.DeleteFunc(top.steering, func(other *steer) bool { return other == s })
	top.place(s.queued(top.asker))
	top.publishQueue()
	c.a.notify(top, "“"+c.named()+"” finished before it read your message, so it is sent as your next message.")
	if err := c.a.kick(top); err != nil {
		log.Debug().Str("session", top.sessionID()).Err(err).Msg("Failed to dispatch steer missed by finished subagent")
	}
}

// closeSteering disables steering on c and returns unread parent steers while forwarding missed user steers.
func (c *child) closeSteering() string {
	c.mu.Lock()
	c.steering = false
	c.r.mu.Lock()
	pending := c.r.steering
	c.r.steering = nil
	c.r.mu.Unlock()
	c.mu.Unlock()
	var late []string
	for _, s := range pending {
		switch {
		case s.from == fromParent:
			late = append(late, s.text)
		case s.of != nil && s.of.to == c:
			c.missed(s.of)
		}
	}
	return strings.TrimSpace(strings.Join(late, "\n"))
}

// heldStop is the queue hold reason shown when a user stops a turn before steering is read.
const heldStop = "you stopped the reply"

// unsteered returns unread root steers and redirects to the queue when a turn ends (r.mu held).
func (a *Agent) unsteered(r *run) {
	var left []*steer
	r.steering = slices.DeleteFunc(r.steering, func(s *steer) bool {
		if s.to != nil {
			return false
		}
		left = append(left, s)
		return true
	})
	if r.redirect != nil {
		left = append(left, r.redirect.parts...)
		r.redirect = nil
	}
	if len(left) == 0 {
		return
	}
	for _, s := range left {
		r.place(s.queued(r.asker))
	}
	if r.halt == hooks.StopAsked {
		// Preserve an existing provider-exhaustion queue pause.
		if r.heldOn == "" {
			r.holdQueue(heldStop, "")
		} else {
			r.publishQueue()
		}
		if len(left) == 1 {
			a.notify(r, "You stopped the reply before the agent read your message, so it waits in the queue. Send another message or /queue "+
				"send to send it.")
			return
		}
		a.notify(r, fmt.Sprintf("You stopped the reply before the agent read your %d messages, so they wait in the queue. Send another "+
			"message or /queue send to send them.", len(left)))
		return
	}
	r.publishQueue()
	if len(left) == 1 {
		a.notify(r, "The reply ended before the agent read your message, so it is sent as your next one.")
		return
	}
	a.notify(r, fmt.Sprintf("The reply ended before the agent read your %d messages, so they are sent next.", len(left)))
}

// leftover returns undelivered user steering and redirect text for the turn result (caller holds r.mu).
func (r *run) leftover() string {
	var left []*steer
	for _, s := range r.steering {
		if s.from == fromPerson && s.of == nil && s.to == nil {
			left = append(left, s)
		}
	}
	if r.redirect != nil {
		left = append(left, r.redirect.parts...)
	}
	slices.SortFunc(left, func(x, y *steer) int { return cmp.Compare(x.seq, y.seq) })
	lines := make([]string, len(left))
	for i, s := range left {
		lines[i] = s.text
	}
	return strings.Join(lines, "\n")
}

// steerMarker wraps steer text in the prompt's steer delimiter tags.
func steerMarker(text string) string {
	return contexts.SteerOpen + "\n" + text + "\n" + contexts.SteerClose
}

// waitingMessages lists pending user steers, queued messages, and late background results in queue order (caller holds r.mu).
func (r *run) waitingMessages() []*agentv1.Pending {
	var out []*agentv1.Pending
	for _, s := range r.steering {
		if s.from != fromPerson || s.of != nil {
			continue
		}
		p := &agentv1.Pending{Id: pendingID(s.seq), Text: cmp.Or(s.display, s.text), State: agentv1.PendingState_PENDING_STATE_STEERING,
			Reached: slices.Clone(s.reached)}
		if s.to != nil {
			p.Subagent = s.to.named()
		}
		out = append(out, p)
	}
	state := agentv1.PendingState_PENDING_STATE_QUEUED
	if r.held != "" {
		state = agentv1.PendingState_PENDING_STATE_HELD
	}
	for _, q := range r.queue {
		switch {
		case q.late:
			out = append(out, &agentv1.Pending{Id: pendingID(q.seq), Text: q.title, State: agentv1.PendingState_PENDING_STATE_HELD, Result: true})
		case q.mine():
			out = append(out, &agentv1.Pending{Id: pendingID(q.seq), Text: q.shown(), State: state})
		}
	}
	return out
}
