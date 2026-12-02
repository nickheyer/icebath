package server

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Who a steer comes from, which says how the agent reading it is told and what becomes of it when it is never read
type origin int

const (
	// The person: at the session's own agent and every subagent running under it, or at one subagent
	fromPerson origin = iota
	// The agent that delegated to the subagent reading it
	fromParent
	// icebath itself, such as the warning to a subagent that its idle limit nears
	fromSystem
)

// Guidance for the reply running, read at the next step of the agent it waits at
type steer struct {
	// Order among what the person sent, which a steer sent on as the next message keeps, and the id the queue names it by; 0 for one that is
	// not the person's
	seq  int
	text string
	// What the person typed, which the queue and the chat show in its place, such as a queued message whose words the model reads otherwise;
	// the text when empty
	display string
	from    origin
	// Spoken in voice mode, so sent on as the next message it runs on the voice chat model
	voice bool
	// Record of the person's steer in the store until it is read, so a restart sends it on as a message
	admission string
	// Id the chat app the person wrote in knows the steer by, empty for one typed in a window
	platform string
	// Subagent the person's steer is for, nil for the session's own agent and every subagent under it
	to *child
	// Subagents the person's steer went to as well, and the names of those that read it
	sent    []*child
	reached []string
	// Taken back by the person before every agent it went to read it
	dropped bool
	// The person's steer at the session's own agent that a subagent's copy stands for, its text read from there; nil for a steer of the
	// subagent's own
	of *steer
}

// Finish reason of an answer kept as interim while the turn goes on to read the guidance that came meanwhile
const steeredReply = "steered"

// The person's steer as the message it is sent as when no step of the reply reads it, in its place among what they sent
func (s *steer) queued() queued {
	return queued{text: s.text, display: s.display, voice: s.voice, admission: s.admission, seq: s.seq, platform: s.platform}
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

// Whether the message may go in its turn: while a hold keeps what the person sent out of line the rest goes on, and while the login the
// session is held to ran out nothing does, r.mu held
func (r *run) goes(q queued) bool {
	return r.held == "" || r.heldOn == "" && !q.mine()
}

// Whether the session has a turn to run: the turn cut short going on, else a message waiting that may go, r.mu held
func (r *run) ready() bool {
	return r.again || slices.ContainsFunc(r.queue, r.goes)
}

// Whether what the hold keeps still waits: a message the person sent, or anything at all while a login ran out, r.mu held
func (r *run) holding() bool {
	if r.heldOn != "" {
		return len(r.queue) > 0
	}
	return slices.ContainsFunc(r.queue, queued.mine)
}

// Lets go of the hold once nothing it keeps waits any more, such as once the person took out the messages it held, r.mu held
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

// Holds what waits in the queue out of line for the reason, until the person sends another message or sends them from the queue: what
// they sent, or everything while the login of the provider given ran out, which a hold of theirs never replaces; nothing when nothing the
// hold is for waits, r.mu held
func (r *run) hold(reason, provider string) {
	if r.heldOn != "" && provider == "" {
		return
	}
	r.held, r.heldOn = reason, provider
	r.unhold()
	r.publishQueue()
}

// Lets what the queue held go again in its order, r.mu held
func (r *run) release() {
	if r.held == "" {
		return
	}
	r.held, r.heldOn = "", ""
	r.publishQueue()
}

// Name of the subagent as the person reads it: the first line of its goal, cut short
func (c *child) named() string {
	line, _, _ := strings.Cut(strings.TrimSpace(c.goal), "\n")
	return strs.Clip(strs.Line(line), 48)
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

// Sends the person's guidance to the reply running, read at the next step of the session's own agent and of every subagent running under
// it; false when no reply runs, the guidance not taken
func (a *Agent) steerAll(ctx context.Context, r *run, text string, voice bool, platform string) bool {
	r.mu.Lock()
	if !r.busy || r.child != nil {
		r.mu.Unlock()
		return false
	}
	s := &steer{seq: r.next(), text: text, from: fromPerson, voice: voice, admission: a.admit(r, text), platform: platform}
	r.steering = append(r.steering, s)
	// A long tool hands its work to the background, so the agent reads the guidance sooner
	r.yield.Store(true)
	r.publishQueue()
	r.mu.Unlock()
	// The person is at the keyboard, so the window of automatic speed runs its length again
	a.heard(r)
	for _, c := range a.owned(ctx, r.sessionID()) {
		a.share(r, s, c)
	}
	return true
}

// Start of what a person whose message the reply running reads at its next step is told
const steeredLead = "The agent reads your message at its next step: "

// Told a person whose message the reply running reads at its next step
func steeredNote(text string) string {
	return steeredLead + "“" + steerPreview(text) + "”."
}

// Gives the subagent its copy of the person's steer at the session's own agent, once and while the session's agent has not read it yet;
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

// Gives a subagent that starts while the session's own agent has not read the person's guidance yet its copy of it, so it reads it at its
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

// Queues the steer for the subagent, read at its next step; false once it stopped taking guidance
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

// Sends the person's guidance to one subagent of the session's spawn tree, read at its next step and shown in the session's queue until
// then; why it was not taken when it was not
func (a *Agent) steerOne(r *run, c *child, text string) (bool, string) {
	r.mu.Lock()
	s := &steer{seq: r.next(), text: text, from: fromPerson, to: c, admission: a.admit(r, text)}
	r.steering = append(r.steering, s)
	r.publishQueue()
	r.mu.Unlock()
	if c.take(&steer{from: fromPerson, of: s}) {
		return true, ""
	}
	r.mu.Lock()
	r.steering = slices.DeleteFunc(r.steering, func(other *steer) bool { return other == s })
	r.publishQueue()
	r.mu.Unlock()
	a.settleQueued(s.admission, "refused")
	return false, "“" + c.named() + "” is finishing or has finished, so it takes no more messages."
}

// Whether guidance waits for the agent's next step that an answer it just gave waits for: at the session's own agent the person's for every
// agent, at a subagent what the person or the agent that delegated sent and did not take back. A note of icebath's, such as that the idle
// limit nears, never holds an answer back
func (r *run) guided() bool {
	r.mu.Lock()
	c := r.child
	waiting := slices.Clone(r.steering)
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

// Delivers the guidance waiting at the agent as a message where it stands in its conversation, read at the step it takes now. Whether
// anything was delivered
func (a *Agent) steered(store sessions.Store, r *run) (bool, error) {
	delivered, err := a.deliverSteers(store, r)
	return err == nil && len(delivered) > 0, err
}

// Delivers the guidance waiting at the agent as messages where it stands in its conversation: the person's steers at the session's own agent
// with the subagents named that got them too; at a subagent what the person sent it, what the agent that delegated to it sent and what
// icebath notes. The messages it stored, those stored before a failure with it
func (a *Agent) deliverSteers(store sessions.Store, r *run) ([]*sessionsv1.Message, error) {
	r.mu.Lock()
	c := r.child
	var due []*steer
	r.steering = slices.DeleteFunc(r.steering, func(s *steer) bool {
		// The person's steer for one subagent stays in the session's queue until that subagent reads it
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
	// The steers the message of what was typed delivers, the subagent's copies of the person's among them, and those of icebath's notes
	var said, copies, quiet []*steer
	top := r
	if c != nil {
		top = c.root()
	}
	for _, s := range due {
		switch {
		case s.from == fromSystem:
			system, quiet = append(system, s.text), append(quiet, s)
		case s.of != nil:
			// A copy of the person's guidance reads its text where the person keeps it, the last change of it with it
			top.mu.Lock()
			text, dropped, mine := s.of.text, s.of.dropped, s.of.to == c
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
				typed = append(typed, "The person who started this session sent this to you:\n"+text)
			} else {
				typed = append(typed, "The person who started this session sent this to every agent working on it, the agent that delegated to "+
					"you included:\n"+text)
			}
		default:
			typed, said = append(typed, s.text), append(said, s)
			if c == nil {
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
			// The person's own words show in the chat, as they typed them
			shown = strings.Join(texts(due), "\n\n")
		}
		sent := steerMarker(strings.Join(typed, "\n\n"))
		r.mu.Lock()
		refer := r.referring
		r.mu.Unlock()
		var attached []*sessionsv1.Attachment
		if c == nil && refer != nil {
			// What the @ references of the person's own words attach goes with them as with a message of theirs; guidance whose references
			// take more of the window than a message may goes without, the person told why
			added, kept, err := refer(shown)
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
	// What was typed is read: the person's own steers settled in the store, the subagent's copies told to the session as read
	read := func() {
		if c == nil {
			for _, s := range said {
				a.settleQueued(s.admission, "delivered")
			}
			return
		}
		for _, s := range copies {
			c.reached(top, s.of)
		}
	}
	for i, message := range messages {
		if err := a.append(store, r, message); err != nil {
			// What could not be kept waits again, so the next step or the turn's end sends it on, and what was kept is not sent twice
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
	}
	if c == nil && len(shared) > 0 {
		a.tell(r, "Also sent to "+strs.And(names)+".")
	}
	return messages, nil
}

// Ids the chat apps know the person's own steers by, one to a line, which the message that delivers them is found by when one of them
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

// What the person typed of each of their own steers
func texts(steers []*steer) []string {
	out := make([]string, 0, len(steers))
	for _, s := range steers {
		if s.from == fromPerson && s.of == nil {
			out = append(out, cmp.Or(s.display, s.text))
		}
	}
	return out
}

// Tells the session the subagent read the person's steer: among those that read it in its queue, and once it is the one the steer was
// for, out of the queue with a note saying so
func (c *child) reached(top *run, s *steer) {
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
	c.a.settleQueued(s.admission, "delivered")
	top.publishQueue()
	c.a.notify(top, "“"+c.named()+"” read your message: “"+steerPreview(s.text)+"”.")
}

// The person's steer for the subagent, which it finished before it read: read by the session's own agent at its next step instead, or sent
// as the person's next message when no reply runs, and the person told so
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
	top.place(s.queued())
	top.publishQueue()
	c.a.notify(top, "“"+c.named()+"” finished before it read your message, so it is sent as your next message.")
	if err := c.a.kick(top); err != nil {
		log.Debug().Str("session", top.sessionID()).Err(err).Msg("Could not send the message a subagent missed")
	}
}

// Stops taking guidance and gives back what the agent that delegated sent and the subagent never read, for its entry; the person's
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

// Sends the person's guidance the reply ended before the session's own agent read on as the next message, in its place among what the
// person sent, and says so; r.mu held
func (a *Agent) unsteered(r *run) {
	moved := 0
	r.steering = slices.DeleteFunc(r.steering, func(s *steer) bool {
		if s.to != nil {
			return false
		}
		r.place(s.queued())
		moved++
		return true
	})
	if moved == 0 {
		return
	}
	r.publishQueue()
	if moved == 1 {
		a.notify(r, "The reply ended before the agent read your message, so it is sent as your next one.")
		return
	}
	a.notify(r, fmt.Sprintf("The reply ended before the agent read your %d messages, so they are sent next.", moved))
}

// Guidance as the model is sent it, inside the marks the prompt names as the only text mid turn that is the user's own
func steerMarker(text string) string {
	return agentprompt.SteerOpen + "\n" + text + "\n" + agentprompt.SteerClose
}

// The messages the person sent that the agent has not read yet, in the order they go: those steering the reply first, then the queued and
// held ones, r.mu held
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
		if q.mine() {
			out = append(out, &agentv1.Pending{Id: pendingID(q.seq), Text: q.shown(), State: state})
		}
	}
	return out
}
