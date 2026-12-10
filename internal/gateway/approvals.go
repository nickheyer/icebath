package gateway

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// shownPrompt tracks an approval prompt posted in a chat, its choices, reaction seeds, and whether an answer is in flight.
type shownPrompt struct {
	message, text string
	choices       []Choice
	at            time.Time
	seeded        []string
	observed      bool
	answering     bool
	settled       string
}

// cardAgent is an optional Agent interface for enforcing card authority, toggling deny-only mode, and observing settlement.
type cardAgent interface {
	ApproveCard(ctx context.Context, session, id, choice, by string, may func(approvals.Authority) bool) error
	RestrictCard(session, id string, restricted bool)
	ObserveCard(session, id string, observe func(reason string)) bool
}

// mayAnswer returns a predicate checking whether a chat member is authorized to submit choice for an approval prompt.
func mayAnswer(from Person, choice string) func(approvals.Authority) bool {
	actor := strings.TrimSpace(from.ID)
	deny := approvals.Canonical(choice) == approvals.Deny
	has := func(id string) bool {
		return id != "" && (id == actor || slices.Contains(from.Aliases, id))
	}
	return func(auth approvals.Authority) bool {
		if actor == "" {
			return false
		}
		if auth.ApproversOnly {
			if deny {
				return true
			}
			return !slices.Contains(auth.Approvers, "*") && slices.ContainsFunc(auth.Approvers, has)
		}
		if slices.Contains(auth.Approvers, "*") {
			return true
		}
		return has(auth.RequesterID) || slices.ContainsFunc(auth.Approvers, has)
	}
}

// settledOutcome returns the closing status text for an approval prompt resolved outside this chat.
func settledOutcome(reason string) string {
	switch reason {
	case approvals.SettledResolved:
		return "No longer waiting: answered elsewhere."
	case approvals.SettledTimeout:
		return "No longer waiting: timed out."
	case approvals.SettledInterrupted:
		return "No longer waiting: the turn stopped before an answer arrived."
	case approvals.SettledClosed:
		return "No longer waiting: the session closed before an answer arrived."
	case approvals.SettledUndelivered:
		return "No longer waiting: the prompt could not be delivered."
	}
	return "No longer waiting: answered elsewhere or timed out."
}

// spokenAnswers maps text keywords and reactions to the approval choices they represent.
var spokenAnswers = map[string]string{"approve": approvals.Once, "approved": approvals.Once, "yes": approvals.Once, "y": approvals.Once,
	"ok": approvals.Once, "okay": approvals.Once, "confirm": approvals.Once, "allow": approvals.Once, "👍": approvals.Once,
	"always": approvals.Always, "session": approvals.Session, "deny": approvals.Deny, "denied": approvals.Deny, "no": approvals.Deny,
	"n": approvals.Deny, "reject": approvals.Deny, "cancel": approvals.Deny, "👎": approvals.Deny}

// answerWords maps approval choices to the text keywords shown when buttons are unavailable.
var answerWords = map[string]string{approvals.Once: "yes", approvals.Session: "session", approvals.Always: "always", approvals.Deny: "no"}

// answerStyles maps approval choices to button styles on platforms that support button colors.
var answerStyles = map[string]string{approvals.Once: ButtonGo, approvals.Always: ButtonMain, approvals.Deny: ButtonStop}

// answerEmoji lists accepted reaction emoji per approval choice, ordered with the bot's seed reaction first.
var answerEmoji = map[string][]string{
	approvals.Once:    {"✅", "☑" + selector, "✔" + selector, "👍"},
	approvals.Session: {"🌀"},
	approvals.Always:  {"♾" + selector},
	approvals.Deny:    {"❌", "❎", "👎"},
}

// reactionAnswers maps stripped reaction emoji (without variation selector U+FE0F) to approval choices.
var reactionAnswers = func() map[string]string {
	out := map[string]string{}
	for choice, emojis := range answerEmoji {
		for _, emoji := range emojis {
			out[strings.ReplaceAll(emoji, selector, "")] = choice
		}
	}
	return out
}()

// answerMark returns the first supported reaction emoji for choice on conn, or empty if none is supported.
func answerMark(conn Connection, choice string) string {
	for _, emoji := range answerEmoji[choice] {
		if takes(conn, emoji) {
			return emoji
		}
	}
	return ""
}

// takes reports whether conn accepts emoji as a reaction, ignoring variation selector U+FE0F.
func takes(conn Connection, emoji string) bool {
	marked, ok := conn.(Marked)
	if !ok {
		return true
	}
	marks := marked.Marks()
	if len(marks) == 0 {
		return true
	}
	plain := strings.ReplaceAll(emoji, selector, "")
	return slices.ContainsFunc(marks, func(mark string) bool { return strings.ReplaceAll(mark, selector, "") == plain })
}

// keycaps lists keycap emoji for options 1-10 and regional letters A-B for options 11-12.
var keycaps = func() []string {
	var out []string
	for n := '1'; n <= '9'; n++ {
		out = append(out, string(n)+selector+string(rune(0x20E3)))
	}
	return append(out, string(rune(0x1F51F)), string(rune(0x1F170))+selector, string(rune(0x1F171))+selector)
}()

// keycapOf returns the zero-based option index for a keycap emoji, or false if emoji is not a keycap.
func keycapOf(emoji string) (int, bool) {
	emoji = strings.ReplaceAll(emoji, selector, "")
	for i, keycap := range keycaps {
		if strings.ReplaceAll(keycap, selector, "") == emoji {
			return i, true
		}
	}
	return 0, false
}

// seed adds reaction emoji under a bot message on platforms that support reactions, returning the emoji that succeeded.
func (g *Gateway) seed(ctx context.Context, link *Link, chat Chat, message string, emojis []string) []string {
	conn, err := link.connection()
	if err != nil || message == "" {
		return nil
	}
	reactor, ok := conn.(Reactor)
	if !ok {
		return nil
	}
	var set []string
	for _, emoji := range emojis {
		if err := reactor.React(ctx, chat, message, emoji); err != nil {
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not add reaction option under message")
			continue
		}
		set = append(set, emoji)
	}
	return set
}

// unseed removes bot-added reaction options from message after the prompt is resolved.
func (g *Gateway) unseed(ctx context.Context, link *Link, chat Chat, message string, emojis []string) {
	if len(emojis) == 0 {
		return
	}
	conn, err := link.connection()
	if err != nil {
		return
	}
	if reactor, ok := conn.(Reactor); ok {
		for _, emoji := range emojis {
			reactor.Unreact(ctx, chat, message, emoji)
		}
	}
}

// opened records an approval prompt posted in a chat so it can be edited when resolved.
func (g *Gateway) opened(r *route, approval Approval, text, message string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prompts == nil {
		r.prompts = map[string]*shownPrompt{}
	}
	r.prompts[approval.ID] = &shownPrompt{message: message, text: text, choices: approval.Choices, at: clock()}
}

// closed removes buttons and appends the outcome to an open prompt, or defers settlement while an answer is in flight.
func (g *Gateway) closed(ctx context.Context, link *Link, r *route, id, outcome string) {
	r.mu.Lock()
	shown := r.prompts[id]
	if shown == nil {
		r.mu.Unlock()
		return
	}
	if shown.answering {
		shown.settled = outcome
		r.mu.Unlock()
		return
	}
	delete(r.prompts, id)
	r.mu.Unlock()
	g.shut(ctx, link, r, shown, outcome)
}

// shut updates a posted prompt message to remove its buttons and show the final outcome.
func (g *Gateway) shut(ctx context.Context, link *Link, r *route, shown *shownPrompt, outcome string) {
	if shown == nil || shown.message == "" {
		return
	}
	// Remove bot-seeded reaction options.
	g.unseed(ctx, link, r.chat(), shown.message, shown.seeded)
	conn, err := link.connection()
	if err != nil {
		return
	}
	editor, ok := conn.(Editor)
	if !ok {
		return
	}
	before, after := link.split(shown.text), link.split(shown.text+"\n\n"+outcome)
	if len(before) == 0 || len(after) == 0 {
		return
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	chat := r.chat()
	// Append the outcome to the final message chunk if it fits without changing earlier chunks; otherwise post it as a follow-up message.
	last, extra := before[len(before)-1], link.split(outcome)
	if len(after) == len(before) && slices.Equal(after[:len(after)-1], before[:len(before)-1]) {
		last, extra = after[len(after)-1], nil
	}
	if err := editor.Edit(ctx, chat, shown.message, Outgoing{Text: last}); err != nil {
		link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not update resolved prompt in chat")
	}
	for _, part := range extra {
		if _, err := conn.Send(ctx, chat, Outgoing{Text: part, Silent: true}); err != nil {
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Could not post resolved prompt outcome in chat")
			return
		}
	}
}

// decided forwards a button press on an approval prompt to the agent, updates the prompt message, and acknowledges the press.
func (g *Gateway) decided(ctx context.Context, link *Link, r *route, agent Agent, session string, message Message, id, choice string) error {
	g.acknowledge(ctx, link, *message.Press, g.settled(ctx, link, r, agent, session, message.From, id, choice))
	return nil
}

// spoken checks whether message is a single approval keyword for the oldest matching pending prompt in the chat.
func (g *Gateway) spoken(ctx context.Context, link *Link, r *route, agent Agent, message Message) bool {
	choice, ok := spokenAnswers[strings.ToLower(strings.TrimSpace(message.Text))]
	if !ok || len(message.Files) > 0 {
		return false
	}
	r.mu.Lock()
	session, id := r.Session, ""
	var oldest *shownPrompt
	for waiting, shown := range r.prompts {
		takes := slices.ContainsFunc(shown.choices, func(known Choice) bool { return known.Value == choice })
		if r.prompted[waiting] && takes && (oldest == nil || shown.at.Before(oldest.at)) {
			id, oldest = waiting, shown
		}
	}
	r.mu.Unlock()
	if id == "" {
		return false
	}
	if refusal := g.settled(ctx, link, r, agent, session, message.From, id, choice); refusal != "" {
		g.brief(ctx, link, r, refusal)
	}
	return true
}

// settled submits a chat answer for an approval prompt, updates the prompt message on success, and returns any rejection error text.
func (g *Gateway) settled(ctx context.Context, link *Link, r *route, agent Agent, session string, from Person, id, choice string) string {
	// Mark the prompt as in flight so concurrent settlement events defer closing it.
	r.mu.Lock()
	waiting, shown := r.prompted[id], r.prompts[id]
	if !waiting {
		r.mu.Unlock()
		return "That prompt is not waiting for an answer here. It was already answered, or someone else must answer it."
	}
	if shown != nil {
		shown.answering = true
	}
	r.mu.Unlock()
	who := strings.TrimSpace(strs.Filled(from.Name, from.ID))
	var err error
	if cards, ok := agent.(cardAgent); ok {
		err = cards.ApproveCard(ctx, session, id, choice, who, mayAnswer(from, choice))
	} else {
		err = agent.Approve(ctx, session, id, choice)
	}
	if err != nil {
		var outcome string
		r.mu.Lock()
		if shown != nil {
			shown.answering = false
			if shown.settled != "" && r.prompts[id] == shown {
				outcome = shown.settled
				delete(r.prompts, id)
			} else if !r.prompted[id] && !shown.observed && r.prompts[id] == shown {
				outcome = settledOutcome("")
				delete(r.prompts, id)
			}
		}
		r.mu.Unlock()
		if outcome != "" {
			g.shut(ctx, link, r, shown, outcome)
		}
		return strs.Full(err.Error())
	}
	r.mu.Lock()
	if r.prompts[id] == shown {
		delete(r.prompts, id)
	}
	r.mu.Unlock()
	label := choice
	if shown != nil {
		for _, known := range shown.choices {
			if known.Value == choice {
				label = known.Label
			}
		}
	}
	mark := "✅"
	if choice == approvals.Deny {
		mark = "❌"
	}
	outcome := mark + " " + strs.Capital(label)
	if who != "" {
		outcome += ", answered by " + who
	}
	g.shut(ctx, link, r, shown, outcome+".")
	return ""
}
