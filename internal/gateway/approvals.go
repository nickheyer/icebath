package gateway

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// An approval prompt as its chat shows it: the message that carries its buttons, what it says, the answers it takes and when it was
// shown, the emoji the bot set on it for its answers, where the app has no buttons, whether a settle observer closes it with its reason,
// whether an answer in this chat is waiting on the agent, and any settle reason heard meanwhile
type shownPrompt struct {
	message, text string
	choices       []Choice
	at            time.Time
	seeded        []string
	observed      bool
	answering     bool
	settled       string
}

// Optional approval-card operations implemented by an agent that enforces card authority, lifts deny-only once posted, and reports
// settle reasons
type cardAgent interface {
	ApproveCard(ctx context.Context, session, id, choice, by string, may func(approvals.Authority) bool) error
	RestrictCard(session, id string, restricted bool)
	ObserveCard(session, id string, observe func(reason string)) bool
}

// mayAnswer reports whether a chat member's press, word or reaction may answer a prompt with the recorded authority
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

// Closing line shown in the chat for each reason a prompt left the approval queue without being answered in this chat
func settledOutcome(reason string) string {
	switch reason {
	case approvals.SettledResolved:
		return "No longer waiting: answered elsewhere."
	case approvals.SettledTimeout:
		return "No longer waiting: no answer came in time."
	case approvals.SettledInterrupted:
		return "No longer waiting: the turn stopped before an answer came."
	case approvals.SettledClosed:
		return "No longer waiting: the session closed before an answer came."
	case approvals.SettledUndelivered:
		return "No longer waiting: the prompt could not be delivered."
	}
	return "No longer waiting: answered elsewhere, or no answer came in time."
}

// Words a user answers a waiting approval prompt with in place of a button, each with the answer it stands for
var spokenAnswers = map[string]string{"approve": approvals.Once, "approved": approvals.Once, "yes": approvals.Once, "y": approvals.Once,
	"ok": approvals.Once, "okay": approvals.Once, "confirm": approvals.Once, "allow": approvals.Once, "👍": approvals.Once,
	"always": approvals.Always, "session": approvals.Session, "deny": approvals.Deny, "denied": approvals.Deny, "no": approvals.Deny,
	"n": approvals.Deny, "reject": approvals.Deny, "cancel": approvals.Deny, "👎": approvals.Deny}

// The word a prompt in a chat with no buttons names for each answer, which the chat takes as that answer
var answerWords = map[string]string{approvals.Once: "yes", approvals.Session: "session", approvals.Always: "always", approvals.Deny: "no"}

// How the button of each answer looks where the app colours its buttons
var answerStyles = map[string]string{approvals.Once: ButtonGo, approvals.Always: ButtonMain, approvals.Deny: ButtonStop}

// The emoji that stand for each answer of an approval prompt on an app with no buttons, the one the bot sets under a prompt first and
// those that say the same after it: the bot sets the first of them the app takes as a reaction, and a user answers with any of them
var answerEmoji = map[string][]string{
	approvals.Once:    {"✅", "☑" + selector, "✔" + selector, "👍"},
	approvals.Session: {"🌀"},
	approvals.Always:  {"♾" + selector},
	approvals.Deny:    {"❌", "❎", "👎"},
}

// Every emoji a user answers a waiting approval prompt with by setting it on the prompt, each with the answer it stands for, written
// without the mark that asks for an emoji's coloured form
var reactionAnswers = func() map[string]string {
	out := map[string]string{}
	for choice, emojis := range answerEmoji {
		for _, emoji := range emojis {
			out[strings.ReplaceAll(emoji, selector, "")] = choice
		}
	}
	return out
}()

// The emoji the bot sets under a prompt for the answer on the app of the connection, the first of those that stand for it the app takes;
// empty where it takes none of them, and the answer is named by its word alone
func answerMark(conn Connection, choice string) string {
	for _, emoji := range answerEmoji[choice] {
		if takes(conn, emoji) {
			return emoji
		}
	}
	return ""
}

// Whether the app of the connection takes the emoji as a reaction: any emoji where the connection names none, otherwise those it names,
// with or without the mark that asks for an emoji's coloured form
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

// The emoji that answers each choice of a question by its place, set under the question on an app with no buttons: the keycaps of one to
// ten, then the letters A and B for eleven and twelve
var keycaps = func() []string {
	var out []string
	for n := '1'; n <= '9'; n++ {
		out = append(out, string(n)+selector+string(rune(0x20E3)))
	}
	return append(out, string(rune(0x1F51F)), string(rune(0x1F170))+selector, string(rune(0x1F171))+selector)
}()

// The place among the choices a keycap emoji stands for, false for any other emoji
func keycapOf(emoji string) (int, bool) {
	emoji = strings.ReplaceAll(emoji, selector, "")
	for i, keycap := range keycaps {
		if strings.ReplaceAll(keycap, selector, "") == emoji {
			return i, true
		}
	}
	return 0, false
}

// Sets the emoji under a message of the bot, on an app whose connection marks messages: those it could set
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
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("An emoji to answer with could not be set under a message")
			continue
		}
		set = append(set, emoji)
	}
	return set
}

// Takes the emoji the bot set under a message off again, once what they answered was answered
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

// Keeps how the chat shows the prompt of an approval, so it is closed where it stands once it was answered
func (g *Gateway) opened(r *route, approval Approval, text, message string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prompts == nil {
		r.prompts = map[string]*shownPrompt{}
	}
	r.prompts[approval.ID] = &shownPrompt{message: message, text: text, choices: approval.Choices, at: clock()}
}

// Closes the prompt of the id where the chat shows it, when the chat still shows it open and no answer in this chat is waiting on the
// agent. When an answer in this chat is waiting on the agent, the settle reason is kept so the prompt closes with it if the agent refuses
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

// shut closes a prompt where the chat shows it, on an app that can edit messages: its buttons are removed and its outcome is added under
// it, so nobody presses an answer that no longer counts.
func (g *Gateway) shut(ctx context.Context, link *Link, r *route, shown *shownPrompt, outcome string) {
	if shown == nil || shown.message == "" {
		return
	}
	// The emoji the bot set under it to answer with go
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
	// The message with the buttons shows the prompt's last part. When the outcome fits after it, so the earlier parts stay as posted, that
	// message shows its part with the outcome. Otherwise it keeps its part without the buttons, and the outcome goes in a new message, so
	// none of the prompt is lost.
	last, extra := before[len(before)-1], link.split(outcome)
	if len(after) == len(before) && slices.Equal(after[:len(after)-1], before[:len(before)-1]) {
		last, extra = after[len(after)-1], nil
	}
	if err := editor.Edit(ctx, chat, shown.message, Outgoing{Text: last}); err != nil {
		link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("An answered prompt could not be closed in its chat")
	}
	for _, part := range extra {
		if _, err := conn.Send(ctx, chat, Outgoing{Text: part, Silent: true}); err != nil {
			link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("An answered prompt's outcome could not be posted in its chat")
			return
		}
	}
}

// What comes of a pressed answer of an approval prompt: the answer goes to the agent, the prompt is closed saying what was answered and
// by whom, and the press is answered where the app waits for one, with why when the answer did not count
func (g *Gateway) decided(ctx context.Context, link *Link, r *route, agent Agent, session string, message Message, id, choice string) error {
	g.acknowledge(ctx, link, *message.Press, g.settled(ctx, link, r, agent, session, message.From, id, choice))
	return nil
}

// Takes a message that is nothing but a word answering the approval prompt that waits longest in the chat, such as yes or deny, as that
// answer: true when it was one. A word the prompt has no such answer for, or a chat no prompt waits in, leaves the message to the agent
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

// Gives the agent an answer to the approval prompt of the id and closes the prompt where the chat shows it, saying what was answered
// and by whom. Why the answer did not count, empty when it did: the prompt waits no more in this chat, such as one of another user's
// session in a chat that keeps people apart, or the agent would not take the answer, which leaves the prompt open
func (g *Gateway) settled(ctx context.Context, link *Link, r *route, agent Agent, session string, from Person, id, choice string) string {
	// The prompt is this answer's to close from here on, whatever the agent tells of it meanwhile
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
