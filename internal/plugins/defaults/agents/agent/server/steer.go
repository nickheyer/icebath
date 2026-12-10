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

// Who a steer comes from, which says how the agent reading it is told and what becomes of it when it is never read
type origin int

const (
	// The user: at the session's own agent and every subagent running under it, or at one subagent
	fromPerson origin = iota
	// The agent that delegated to the subagent reading it
	fromParent
	// icebath itself, such as the warning to a subagent that its idle limit nears
	fromSystem
)

// Guidance for the reply running, read at the next step of the agent it waits at
type steer struct {
	// Order among what the user sent, which a steer sent on as the next message keeps, and the id the queue names it by; 0 for one that is
	// not the user's
	seq  int
	text string
	// What the user typed, which the queue and the window show in its place, such as a queued message whose words the model reads
	// otherwise; the text when empty
	display string
	from    origin
	// Spoken in voice mode, so sent on as the next message it runs on the voice mode model
	voice bool
	// The person cut a spoken reply off before it, so the session's own agent reads that note before the text
	cut bool
	// Record of the user's steer in the store until it is read, so a restart sends it on as a message
	admission string
	// Id the chat app the user wrote in knows the steer by, empty for one typed in a window
	platform string
	// Who wrote it and in what words besides its text, zero for the person at a window
	byline
	// Subagent the user's steer is for, nil for the session's own agent and every subagent under it
	to *child
	// Subagents the user's steer went to as well, and the names of those that read it
	sent    []*child
	reached []string
	// Taken back by the user before every agent it went to read it
	dropped bool
	// The user's steer at the session's own agent that a subagent's copy stands for, its text read from there. nil for a steer of the
	// subagent's own
	of *steer
}

// Finish reason of an answer kept as interim while the turn goes on to read the guidance that came meanwhile
const steeredReply = "steered"

// The user's steer as the message it is sent as when no step of the reply reads it, in its place among what they sent, for the person
// who asked in the turn it joined
func (s *steer) queued(asker approvals.Asker) queued {
	q := queued{text: s.words(), display: s.display, voice: s.voice, admission: s.admission, seq: s.seq, platform: s.platform, asker: asker,
		byline: s.byline}
	if s.cut {
		q.display = cmp.Or(s.display, s.text)
	}
	return q
}

// The text of the user's steer as the session's own agent reads it, after the note that the person cut a spoken reply off when they did
func (s *steer) words() string {
	if s.cut {
		return speechInterrupted + "\n\n" + s.text
	}
	return s.text
}

// Next number in the order of what the session's queue and steering hold, r.mu held
func (r *run) next() int {
	r.seq++
	return r.seq
}

// Id the queue names the message of the number by
func pendingID(seq int) string { return strconv.Itoa(seq) }

// Puts the message at the end of the queue, numbered in the order things are sent, r.mu held
func (r *run) push(q queued) {
	if q.seq == 0 {
		q.seq = r.next()
	}
	r.queue = append(r.queue, q)
}

// Puts the message among the queue by its number, ahead of everything sent after it, r.mu held
func (r *run) place(q queued) {
	at := slices.IndexFunc(r.queue, func(other queued) bool { return other.seq > q.seq })
	if at < 0 {
		r.queue = append(r.queue, q)
		return
	}
	r.queue = slices.Insert(r.queue, at, q)
}

// goes reports whether the message can start its turn, with r.mu held. A late background result never does before the user releases it.
// A hold keeps the user's own messages back while the rest continues, and a hold for an account that ran out keeps everything back.
func (r *run) goes(q queued) bool {
	return !q.late && (r.held == "" || r.heldOn == "" && !q.mine())
}

// Whether the session has a turn to run, by the rule work starts one by (runnable in agent.go), r.mu held
func (r *run) ready() bool {
	return r.runnable()
}

// Whether what the hold keeps still waits: a message the user sent, or anything at all while an account ran out, r.mu held
func (r *run) holding() bool {
	if r.heldOn != "" {
		return len(r.queue) > 0
	}
	return slices.ContainsFunc(r.queue, queued.mine)
}

// Lets go of the hold once nothing it keeps waits any more, such as once the user took out the messages it held, r.mu held
func (r *run) unhold() {
	if r.held != "" && !r.holding() {
		r.held, r.heldOn = "", ""
	}
}

// Starts the session's turn when none runs and something may go, r.mu held
func (a *Agent) kick(r *run) error {
	if r.busy || !r.ready() {
		return nil
	}
	return a.start(r)
}

// Holds what waits in the queue out of line for the reason, until the user sends another message or sends them from the queue: what
// they sent, or everything while the account of the provider given ran out, which a hold of theirs never replaces. Nothing when nothing the
// hold is for waits, r.mu held
func (r *run) holdQueue(reason, provider string) {
	if r.heldOn != "" && provider == "" {
		return
	}
	r.held, r.heldOn = reason, provider
	r.unhold()
	r.publishQueue()
}

// release lets everything that waited for the user start again in queue order, with r.mu held: the messages that a hold kept back, and
// each late background result, which then starts its reply like any other result.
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

// heldWhy returns the reason that listed messages wait for the user, in the words that follow "held because", with r.mu held: the hold's
// reason, otherwise the reason for a late background result. It is empty when nothing waits for the user.
func (r *run) heldWhy() string {
	if r.held == "" && slices.ContainsFunc(r.queue, func(q queued) bool { return q.late }) {
		return heldLate
	}
	return r.held
}

// named returns the subagent's name for the user: its full goal on one line.
func (c *child) named() string {
	return strs.Line(c.goal)
}

// Whether the subagent runs below the agent of the run, a child of it or deeper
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

// Sends the user's guidance to the reply running, read at the next step of the session's own agent and of every subagent running under
// it. The sender is the chat id of the person who sent it, empty for a window, a run or an agent. false when no reply runs or a stop of it
// is pending, as no step of it is taken any more, the guidance not taken
func (a *Agent) steerAll(ctx context.Context, r *run, text string, voice bool, platform, sender string, by byline) bool {
	r.mu.Lock()
	if !r.busy || r.child != nil || r.halt != "" {
		r.mu.Unlock()
		return false
	}
	// The note of a spoken reply the person cut off goes with the next of their messages the agent reads. A chat app's message shows as
	// its user wrote it
	s := &steer{seq: r.next(), text: text, display: by.written, from: fromPerson, voice: voice, cut: r.cut, admission: a.admit(r, text, by),
		platform: platform, byline: by}
	r.cut = false
	r.steering = append(r.steering, s)
	r.joined(sender)
	// A long tool hands its work to the background, so the agent reads the guidance sooner
	r.yield.Store(true)
	r.publishQueue()
	r.mu.Unlock()
	// The user is at the keyboard, so the window of automatic speed runs its length again
	a.present(r)
	for _, c := range a.owned(ctx, r.sessionID()) {
		a.share(r, s, c)
	}
	return true
}

// joined records a person's message from the sender joining the running turn, r.mu held. It makes the turn the person's rather than an
// unattended one icebath started, and a turn that carries another sender's message too has no single person who asked, so only the
// approvers answer its prompts
func (r *run) joined(sender string) {
	// A turn a person's message joined answers them, so what it does from here on shows, however icebath started it (muted.go)
	r.unmute()
	r.started = ""
	if r.asker.ID != sender {
		r.asker.ID, r.asker.Name = "", ""
	}
}

// Told a person whose message the reply running reads at its next step
func steeredNote(text string) string {
	return agentlaunch.Steered + "“" + strs.Line(text) + "”."
}

// Gives the subagent its copy of the user's steer at the session's own agent, once and while the session's agent has not read it yet;
// whether the subagent took it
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

// Gives a subagent that starts while the session's own agent has not read the user's guidance yet its copy of it, so it reads it at its
// first step
func (c *child) inherit() {
	top := c.root()
	top.mu.Lock()
	waiting := slices.Clone(top.steering)
	top.mu.Unlock()
	for _, s := range waiting {
		c.a.share(top, s, c)
	}
}

// Queues the steer for the subagent, read at its next step. false once it stopped taking guidance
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

// Sends the user's guidance to one subagent of the session's spawn tree, read at its next step and shown in the session's queue until
// then. Why it was not taken when it was not
func (a *Agent) steerOne(r *run, c *child, text string) (bool, string) {
	r.mu.Lock()
	s := &steer{seq: r.next(), text: text, from: fromPerson, to: c, admission: a.admit(r, text, byline{})}
	r.steering = append(r.steering, s)
	r.publishQueue()
	r.mu.Unlock()
	if c.take(&steer{from: fromPerson, of: s}) {
		// A subagent of the turn running carries the person's message into that turn, and one a turn that ended left running does not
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

// Whether guidance waits for the agent's next step that an answer it just gave waits for: at the session's own agent the user's for every
// agent, at a subagent what the user or the agent that delegated sent and did not take back. A note of icebath's, such as that the idle
// limit nears, never holds an answer back, and nothing does once a stop of the agent's reply is pending, as no step reads it any more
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

// Delivers the guidance waiting at the agent as a message where it stands in its session, read at the step it takes now. Whether
// anything was delivered
func (a *Agent) steered(store sessions.Store, r *run) (bool, error) {
	delivered, err := a.deliverSteers(store, r)
	return err == nil && len(delivered) > 0, err
}

// Delivers the guidance waiting at the agent as messages where it stands in its session: the user's steers at the session's own agent
// with the subagents named that got them too. At a subagent what the user sent it, what the agent that delegated to it sent and what
// icebath notes. The messages it stored, those stored before a failure with it. Nothing once a stop of the agent's reply is pending: the
// guidance waits for the reply's end, which holds it or sends it on (unsteered, closeSteering)
func (a *Agent) deliverSteers(store sessions.Store, r *run) ([]*sessionsv1.Message, error) {
	r.mu.Lock()
	if r.halt != "" {
		r.mu.Unlock()
		return nil, nil
	}
	c := r.child
	var due []*steer
	r.steering = slices.DeleteFunc(r.steering, func(s *steer) bool {
		// The user's steer for one subagent stays in the session's queue until that subagent reads it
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
	// The steers the message of what was typed delivers, the subagent's copies of the user's among them, and those of icebath's notes
	var said, copies, quiet []*steer
	// The keys of the admitted inputs of the user's steers that the message of what was typed delivers: the user's own at the session's
	// own agent, and at a subagent the user's steer for it alone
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
			// A copy of the user's guidance reads its text where the user keeps it, the last change of it with it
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
	// The steers each message delivers, which wait again when it could not be kept
	var covers [][]*steer
	if len(typed) > 0 {
		shown := strings.Join(typed, "\n\n")
		if c == nil {
			// The user's own words show in the session, as they typed them
			shown = strings.Join(texts(due), "\n\n")
		}
		sent := steerMarker(strings.Join(typed, "\n\n"))
		r.mu.Lock()
		refer := r.referring
		r.mu.Unlock()
		var attached []*sessionsv1.Attachment
		if c == nil && refer != nil {
			// What the @ references of the user's own words attach goes with them as with a message of theirs. Guidance whose references
			// take more of the window than a message may goes without, the user told why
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
	// The inputs pass to the claim of the running turn before the message that delivers them is written, so icebath stopping after the
	// write never sends them again as messages of their own
	claim, passed := a.passSteers(store, top, inputs)
	// What was typed is read: the user's own steers settled with the running turn or withdrawn from the queue, the subagent's copies told
	// to the session as read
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
			// What could not be kept waits again, so the next step or the turn's end sends it on, and what was kept is not sent twice. The
			// inputs of the steers whose message was not kept wait at their places in the queue again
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
	log.Info().Str("session", r.sessionID()).Msgf("Delivered %s to the agent at its next step", strs.Count(len(due), "steer"))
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

// passSteers passes the admitted inputs of the user's steers with the keys, which an agent of the running turn of top is about to read,
// to the claim of that turn in the admission ledger, before the message that delivers them is written: each row becomes terminal
// steering under the claim's fence, so it never runs as a turn of its own, also when icebath stops before the turn settles, and the
// settlement of the claim decides it. A turn without a claim, a steer whose input the store did not record and a row the ledger refuses
// to pass, because the input left the queue or the run moved to another session since the claim, pass nothing, and such an input leaves
// the queue once it is read. It returns the claim and the row of each key it passed. The caller holds none of the run's locks.
func (a *Agent) passSteers(store sessions.Store, top *run, keys []string) (*turnClaim, map[string]string) {
	top.mu.Lock()
	c := top.claimed
	top.mu.Unlock()
	if c == nil || len(keys) == 0 {
		return nil, nil
	}
	// The admission of each steer is written after the writes asked before it, so its row exists once they are made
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
			log.Debug().Str("session", session).Str("admission", row).Err(err).Msg("Could not pass a steer to the running turn")
			continue
		}
		c.pass(row, false)
		passed[key] = row
	}
	return c, passed
}

// revertSteers queues the inputs that passSteers passed to the claim again at their places, because the message that was to deliver
// their text could not be written, so the steers wait to be read again. A row the ledger does not queue again stays a transfer whose
// text was never read, which the settlement of the claim queues again.
func (a *Agent) revertSteers(store sessions.Store, top *run, c *turnClaim, passed map[string]string) {
	for _, row := range passed {
		moved, err := store.Ledger().RevertSteer(a.ctx, c.fence, row)
		if err != nil || !moved {
			log.Debug().Str("session", top.sessionID()).Str("admission", row).Err(err).
				Msg("Could not queue a steer whose message was not written again")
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

// pass records the row as a transfer of the claim, with whether an agent of the turn read its text.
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

// passed returns the transfers of the claim for its settlement, nil when the turn holds none.
func (c *turnClaim) passed() map[string]bool {
	c.passing.Lock()
	defer c.passing.Unlock()
	return maps.Clone(c.transfers)
}

// Ids the chat apps know the user's own steers by, one to a line, which the message that delivers them is found by when one of them
// is taken back
func platforms(steers []*steer) string {
	var out []string
	for _, s := range steers {
		if s.from == fromPerson && s.of == nil && s.platform != "" {
			out = append(out, s.platform)
		}
	}
	return strings.Join(out, "\n")
}

// What the user typed of each of their own steers
func texts(steers []*steer) []string {
	out := make([]string, 0, len(steers))
	for _, s := range steers {
		if s.from == fromPerson && s.of == nil {
			out = append(out, cmp.Or(s.display, s.text))
		}
	}
	return out
}

// What of each of the user's own steers its @ references attach from: the words a chat app's user typed alone, never what the chat put
// above them such as other members' messages or the message answered, and all a window's user wrote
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

// Tells the session the subagent read the user's steer: among those that read it in its queue, and once it is the one the steer was
// for, out of the queue with a note saying so. Passed says the input of the steer passed to the claim of the running turn, whose
// settlement decides it, and otherwise the input leaves the queue.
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

// The user's steer for the subagent, which it finished before it read: read by the session's own agent at its next step instead, or sent
// as the user's next message when no reply runs, and the user told so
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
		log.Debug().Str("session", top.sessionID()).Err(err).Msg("Could not send the message a subagent missed")
	}
}

// Stops taking guidance and gives back what the agent that delegated sent and the subagent never read, for its entry. The user's
// guidance for it alone goes on to the session's own agent, and their guidance for every agent is read there anyway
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

// Why the user's messages wait in the queue once they stopped the reply before the agent read their guidance, as the session says it
// after "held because"
const heldStop = "you stopped the reply"

// Sends the user's guidance the reply ended before the session's own agent read on as the next message, in its place among what the
// person sent, and says so: their steers, and their corrections that no step took again. Once the person stopped the reply themselves it
// waits in the queue held instead, with the rest of what they sent, so no reply they did not ask for starts; r.mu held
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
		// A hold for an account that ran out keeps everything back already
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

// leftover returns the person's guidance at the session's own agent that no step read, in the order they sent it, one text to a line: the
// steers and the corrections the turn that ended left, for its result. Empty when none waits; r.mu held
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

// Guidance as the model is sent it, inside the marks the prompt names as the only text mid turn that is the user's own
func steerMarker(text string) string {
	return contexts.SteerOpen + "\n" + text + "\n" + contexts.SteerClose
}

// waitingMessages returns the messages that the agent has not read yet, in queue order, with r.mu held: the user's messages that steer
// the reply first, then their queued and held messages, with each late background result in its place among them, listed by its title.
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
