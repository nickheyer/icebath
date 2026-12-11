package gateway

import (
	"context"
	"slices"
)

// A reply is held to what the message it answers asked for: whether it may stay silent, whether it answers spoken audio, and which
// message its posts answer. A message that arrives while a reply runs does not rewrite what that reply owes. Its rule waits until the
// message joins the running reply, which then owes both, or until that reply ends and the next one answers the messages that waited.
// Without the wait, chatter behind a reply to a question would let that reply end in silence, and a question behind a reply to
// chatter would draw the no-reply notice for a reply that owed none. The waiting messages are saved with the route, so a restart or
// a chat app that reconnects in the middle of a reply still gives each reply the rule of its own message.

// replyRule is what one message asks of the reply that answers it.
type replyRule struct {
	// Message is the chat app's ID of the message, which the reply's posts answer.
	Message string `json:"message,omitempty"`
	// Quiet reports whether the reply may stay silent, and Spoke whether it answers spoken audio.
	Quiet bool `json:"quiet,omitempty"`
	Spoke bool `json:"spoke,omitempty"`
	// Session is the session the message was written to. A rule left by a session the chat moved off, whose waiting messages did
	// not come along, is dropped instead of binding a reply that answers none of them.
	Session string `json:"session,omitempty"`
}

// waiter is a message whose reply has not begun: what it asks of that reply, who sent it, and the reaction it carries until then. An
// agent that tells which message each reply answers (Event.Turn) has each waiter's rule applied to exactly that reply.
type waiter struct {
	replyRule
	// From sent the message, so the reply to it is theirs: the prompts it raises answer to them.
	From Person `json:"from"`
	// Current is set while the rule is the one in force because no reply ran when the message arrived.
	Current bool `json:"current,omitempty"`
	// Marked is set once the message carries the working reaction and its reply has not begun.
	Marked bool `json:"marked,omitempty"`
}

// waitersKept bounds the waiters and the marked messages a route keeps, so messages that never get a reply cannot grow them.
const waitersKept = 32

// waiterOf returns the index of the waiter for message in session, or -1.
func (r *route) waiterOf(message, session string) int {
	return slices.IndexFunc(r.Waiters, func(w waiter) bool { return w.Message == message && w.Session == session })
}

// await records rule among the waiters and reports whether the message is new there. A message that already waits, such as one the
// chat app delivered a second time, keeps its place, its reaction and whether its rule is in force, and takes the rule it is given
// now. The caller holds r.mu.
func (r *route) await(rule replyRule, current bool) bool {
	if rule.Message != "" {
		if at := r.waiterOf(rule.Message, rule.Session); at >= 0 {
			r.Waiters[at].replyRule = rule
			return false
		}
	}
	r.Waiters = append(r.Waiters, waiter{replyRule: rule, From: r.User, Current: current})
	if over := len(r.Waiters) - waitersKept; over > 0 {
		// A waiter dropped for room keeps its reaction's end: it goes with the running reply.
		for _, w := range r.Waiters[:over] {
			if w.Marked {
				r.marks(w.Message)
			}
		}
		r.Waiters = slices.Delete(r.Waiters, 0, over)
	}
	return true
}

// mark records that message carries, or is about to carry, the working reaction: with its waiter while its reply has not begun,
// else among the messages the running reply answers. The caller holds r.mu.
func (r *route) mark(message string) {
	for i := range r.Waiters {
		if w := &r.Waiters[i]; w.Message == message && w.Session == r.Session && !w.Current {
			w.Marked = true
			return
		}
	}
	r.marks(message)
}

// marks adds messages to those whose working reaction ends with the running reply. The caller holds r.mu.
func (r *route) marks(messages ...string) {
	for _, message := range messages {
		if message != "" && !slices.Contains(r.Marked, message) {
			r.Marked = append(r.Marked, message)
		}
	}
	if over := len(r.Marked) - waitersKept; over > 0 {
		r.Marked = slices.Delete(r.Marked, 0, over)
	}
}

// waits reports whether message still waits for its reply to begin in the route's session.
func (r *route) waits(message string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waiterOf(message, r.Session) >= 0
}

// carries reports whether message still has a working reaction to end: its reply has not ended. The caller holds r.mu.
func (r *route) carries(message string) bool {
	return slices.Contains(r.Marked, message) ||
		slices.ContainsFunc(r.Waiters, func(w waiter) bool { return w.Message == message && w.Marked })
}

// unmarked forgets that message carries the working reaction, for a reaction that could not be set. The caller holds r.mu.
func (r *route) unmarked(message string) {
	if at := slices.Index(r.Marked, message); at >= 0 {
		r.Marked = slices.Delete(r.Marked, at, at+1)
	}
	for i := range r.Waiters {
		if r.Waiters[i].Message == message {
			r.Waiters[i].Marked = false
		}
	}
}

// forgot takes back what ruled recorded for a message that never reached its session: its waiter goes, and the rule that waits for
// the next reply is the one of the messages still waiting. A rule already in force stays until the next message sets its own. The
// caller holds r.mu.
func (r *route) forgot(message string) {
	if at := r.waiterOf(message, r.Session); at >= 0 {
		r.Waiters = slices.Delete(r.Waiters, at, at+1)
	}
	r.unmarked(message)
	if r.Next != nil {
		r.Next = r.merged()
	}
}

// settled ends the wait of every waiter: the reactions they carry end with the reply that runs or begins next, which answers them.
// The caller holds r.mu.
func (r *route) settled() {
	for _, w := range r.Waiters {
		if w.Marked {
			r.marks(w.Message)
		}
	}
	r.Waiters = nil
}

// strayed takes every message of the route that still carries the working reaction and every waiter, for a chat that left the
// session they were written to: no reply answers them there any more, and none of that session moves the chat's activity clock
// (active.go). The caller holds r.mu.
func (r *route) strayed() []string {
	messages := r.Marked
	for _, w := range r.Waiters {
		if w.Marked && !slices.Contains(messages, w.Message) {
			messages = append(messages, w.Message)
		}
	}
	r.Marked, r.Waiters, r.Next = nil, nil, nil
	r.Theirs, r.Awaited, r.took = false, false, false
	return messages
}

// merged returns the one rule that stands for every message of the route's session that waits for a reply after the running one,
// as ruled builds it message by message: the newest message's anchor and voice flag, and silence only if each of them allows it. It
// is nil when none waits. The caller holds r.mu.
func (r *route) merged() *replyRule {
	var next *replyRule
	for _, w := range r.Waiters {
		if w.Session != r.Session || w.Current {
			continue
		}
		rule := w.replyRule
		if next != nil {
			rule.Quiet = rule.Quiet && next.Quiet
		}
		next = &rule
	}
	return next
}

// differs reports whether the rule waiting for the next reply would change to next. The caller holds r.mu.
func (r *route) differs(next *replyRule) bool {
	return (next == nil) != (r.Next == nil) || next != nil && *next != *r.Next
}

// ruleTurn holds the reply that begins to what the message it answers asked for, as the agent names that message, and reports
// whether the saved route changed. A reply nobody's message started (unasked) answers no message of the chat: its posts quote none,
// it is not read aloud as the answer to a voice message, and it may stay silent. For a reply to a message, the waiter of that message
// becomes the rule in force and the reply its sender's; the waiters before it had no reply of their own and are dropped, and the
// ones behind it keep waiting. A message without a waiter (a reply that began before a restart or before the chat app reconnected,
// a message typed in another client, a message that already joined a reply) leaves the rule in force, unless that rule belongs to a
// message that still waits: that one waits again, and the reply answers the message the agent names by the rule of a message that
// needs a reply. A rule saved by a route whose waiters are gone becomes the one in force.
func (r *route) ruleTurn(answers string, unasked bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if unasked {
		// A message whose rule was in force waits for its own reply, which this one is not.
		before := len(r.Waiters)
		r.Waiters = r.rewaited(r.Waiters, "")
		next := r.merged()
		changed := r.Asked != "" || !r.Quiet || r.Spoke || r.differs(next) || len(r.Waiters) != before
		r.Asked, r.Quiet, r.Spoke, r.read, r.Next = "", true, false, false, next
		r.replyOf = Person{}
		return changed
	}
	at := r.waiterOf(answers, r.Session)
	if at < 0 {
		r.read = false
		// The rule in force may be that of a message which arrived while nothing ran and still waits for its own reply.
		if answers != "" && slices.ContainsFunc(r.Waiters, func(w waiter) bool { return w.Current && w.Session == r.Session }) {
			r.Waiters = r.rewaited(r.Waiters, answers)
			r.Asked, r.Quiet, r.Spoke, r.Next = answers, false, false, r.merged()
			return true
		}
		if len(r.Waiters) > 0 || r.Next == nil {
			return false
		}
		if r.Next.Session == r.Session {
			r.Asked, r.Quiet, r.Spoke = r.Next.Message, r.Next.Quiet, r.Next.Spoke
		}
		r.Next = nil
		return true
	}
	found := r.Waiters[at]
	for _, w := range r.Waiters[:at+1] {
		if w.Marked {
			r.marks(w.Message)
		}
	}
	r.Waiters = r.rewaited(r.Waiters[at+1:], found.Message)
	r.Asked, r.Quiet, r.Spoke, r.read, r.Next = found.Message, found.Quiet, found.Spoke, false, r.merged()
	r.starter, r.replyOf = found.From, found.From
	// A waiter left the saved list, so the route is saved whatever else changed.
	return true
}

// rewaited returns waiters with every one whose rule was in force waiting again: the reply that begins answers another message,
// named by answered, so each takes its working reaction back from that reply. The caller holds r.mu.
func (r *route) rewaited(waiters []waiter, answered string) []waiter {
	out := slices.Clone(waiters)
	for i := range out {
		w := &out[i]
		if !w.Current {
			continue
		}
		w.Current = false
		if held := slices.Index(r.Marked, w.Message); held >= 0 && w.Message != answered {
			r.Marked = slices.Delete(r.Marked, held, held+1)
			w.Marked = true
		}
	}
	return out
}

// ruled records what message asks of its reply and reports whether the saved route changed. While a reply runs the rule waits in
// Next; one reply answers every message that waited, so it may stay silent only if each of them may. A message that already waits,
// such as one delivered again after a restart, changes neither the order of the waiting messages nor a rule in force that is not its
// own. The caller holds r.mu.
func (r *route) ruled(message string, quiet, spoke bool) bool {
	rule := replyRule{Message: message, Quiet: quiet, Spoke: spoke, Session: r.Session}
	fresh := r.await(rule, !r.busy)
	if !fresh {
		at := r.waiterOf(message, r.Session)
		if r.Waiters[at].Current {
			r.Asked, r.Quiet, r.Spoke = message, quiet, spoke
			return true
		}
		r.Next = r.merged()
		return true
	}
	if r.busy {
		r.Next = r.merged()
		return true
	}
	// Messages that still waited when nothing ran are answered by the reply this message starts.
	for i := range r.Waiters[:len(r.Waiters)-1] {
		if w := &r.Waiters[i]; w.Session == r.Session && !w.Current {
			w.Current = true
			if w.Marked {
				w.Marked = false
				r.marks(w.Message)
			}
		}
	}
	r.Asked, r.Quiet, r.Spoke, r.read, r.Next = message, quiet, spoke, false, nil
	r.replyOf = r.User
	return true
}

// ruleJoined holds the running reply to the waiting rule as well, for a message that joined it: its posts answer that message, and it
// may stay silent only if both may. It reports whether a rule waited, which is then gone.
func (r *route) ruleJoined() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Next == nil {
		return false
	}
	if r.Next.Session == r.Session {
		r.Asked, r.Quiet, r.Spoke, r.read = r.Next.Message, r.Quiet && r.Next.Quiet, r.Next.Spoke, false
	}
	r.Next = nil
	r.settled()
	return true
}

// ruleNext makes the waiting rule the one in force for a reply that began without the agent naming the message it answers, which
// then answers the messages that waited. It reports whether a rule waited.
func (r *route) ruleNext() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Next == nil {
		return false
	}
	if r.Next.Session == r.Session {
		r.Asked, r.Quiet, r.Spoke, r.read = r.Next.Message, r.Next.Quiet, r.Next.Spoke, false
	}
	r.Next = nil
	r.settled()
	return true
}

// ruleRest makes the waiting rule the one in force once the session went idle, so the next reply answers the messages that waited
// and got no reply of their own, and ends every wait. It reports whether the saved route changed.
func (r *route) ruleRest() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := len(r.Waiters) > 0 || r.Next != nil
	r.settled()
	r.replyOf = Person{}
	if r.Next == nil {
		return changed
	}
	if r.Next.Session == r.Session {
		r.Asked, r.Quiet, r.Spoke, r.read = r.Next.Message, r.Next.Quiet, r.Next.Spoke, false
	}
	r.Next = nil
	return true
}

// ruleCarried moves the waiting rule from session from to session to, for the messages that waited behind a reply which outgrew its
// session and now run in the session that replaced it.
func (r *route) ruleCarried(from, to string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Next != nil && r.Next.Session == from {
		r.Next.Session = to
	}
	for i := range r.Waiters {
		if r.Waiters[i].Session == from {
			r.Waiters[i].Session = to
		}
	}
}

// answersBot reports whether the reply the chat is getting, or got last, was started by a bot. A bot takes whatever it is sent for a
// message to answer, so it is sent the model's own words only: no failure or status notice, no line under the reply, and no notice
// that the model stayed silent.
func (r *route) answersBot() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.starter.Bot
}

// replier returns the person the running reply answers, who is told what becomes of it where notices go to one person: the sender of
// the message it answers, or the chat's latest sender for a reply that answers nobody's message.
func (r *route) replier() Person {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.replyOf.ID != "" {
		return r.replyOf
	}
	return r.User
}

// ruleSaved saves the route f follows after the rule in force or the activity clock moved.
func (g *Gateway) ruleSaved(ctx context.Context, f *follow) {
	if err := g.save(ctx, f.link.Config, f.route); err != nil {
		f.link.Log().Debug().Str("chat", f.link.Hashed(f.route.chat().ID)).Err(err).Msg("Could not save what a chat's next reply owes")
	}
}
