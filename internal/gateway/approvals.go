package gateway

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// shownPrompt tracks an approval prompt posted in a chat, its choices, reaction seeds, and whether an answer is in flight.
type shownPrompt struct {
	message, text string
	choices       []Choice
	at            time.Time
	seeded        []string
	// floor is the slash command the prompt confirms, which answering it runs (actors.go confirmedCommand), or empty.
	floor string
	// listOnly marks a prompt raised while only listed approvers may approve: a press or reaction it refuses is refused silently, since
	// in a room of bots a visible refusal can become another bot's input.
	listOnly  bool
	observed  bool
	answering bool
	settled   string
}

// cardAgent is an optional Agent interface for enforcing card authority, toggling deny-only mode, and observing settlement.
type cardAgent interface {
	ApproveCard(ctx context.Context, session, id, choice, by string, may func(approvals.Authority) bool) error
	RestrictCard(session, id string, restricted bool)
	ObserveCard(session, id string, observe func(reason string)) bool
}

// answerAgent is an optional Agent interface that answers several approval prompts at once, as a typed /approve all or /deny all does:
// it checks may against every prompt ids names before it resolves any, then resolves all of them with answer (its choice, the reason
// of a deny, and who answered) or none, and returns the IDs it resolved. A refusal by may is reported as an error.
type answerAgent interface {
	AnswerCards(ctx context.Context, session string, ids []string, answer approvals.Answer, may func(id string, auth approvals.Authority) bool) (
		[]string, error)
}

// denyReasonMost caps the reason a typed /deny relays to the agent.
const denyReasonMost = 280

// approveScope maps a word typed after /approve to the approval scope it chooses, and every other word to an empty string. Always wins
// over session when both are given.
func approveScope(word string) string {
	switch word {
	case "always", "permanent", "permanently":
		return approvals.Always
	case "session", "ses":
		return approvals.Session
	}
	return ""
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

// spokenAnswer returns the approval choice a text keyword or reaction stands for, and whether text is such a keyword or reaction.
func spokenAnswer(text string) (string, bool) {
	switch text {
	case "approve", "approved", "yes", "y", "ok", "okay", "confirm", "allow", "👍":
		return approvals.Once, true
	case "always":
		return approvals.Always, true
	case "session":
		return approvals.Session, true
	case "deny", "denied", "no", "n", "reject", "cancel", "👎":
		return approvals.Deny, true
	}
	return "", false
}

// answerWord returns the text keyword shown for an approval choice when buttons are unavailable, and an empty string when the choice is
// unknown.
func answerWord(choice string) string {
	switch choice {
	case approvals.Once:
		return "yes"
	case approvals.Session:
		return "session"
	case approvals.Always:
		return "always"
	case approvals.Deny:
		return "no"
	}
	return ""
}

// answerStyle returns the button style for an approval choice on platforms that support button colors, and an empty string when the
// button stays plain.
func answerStyle(choice string) string {
	switch choice {
	case approvals.Once:
		return ButtonGo
	case approvals.Always:
		return ButtonMain
	case approvals.Deny:
		return ButtonStop
	}
	return ""
}

// answerEmoji lists accepted reaction emoji per approval choice, ordered with the bot's seed reaction first.
var answerEmoji = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		approvals.Once:    {"✅", "☑" + selector, "✔" + selector, "👍"},
		approvals.Session: {"🌀"},
		approvals.Always:  {"♾" + selector},
		approvals.Deny:    {"❌", "❎", "👎"},
	}
})

// reactionAnswers maps stripped reaction emoji (without variation selector U+FE0F) to approval choices.
var reactionAnswers = sync.OnceValue(func() map[string]string {
	out := map[string]string{}
	for choice, emojis := range answerEmoji() {
		for _, emoji := range emojis {
			out[strings.ReplaceAll(emoji, selector, "")] = choice
		}
	}
	return out
})

// answerMark returns the first supported reaction emoji for choice on conn, or empty if none is supported.
func answerMark(conn Connection, choice string) string {
	for _, emoji := range answerEmoji()[choice] {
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

// keycapMark is the combining enclosing keycap (U+20E3) that follows a digit and the variation selector in a keycap emoji.
const keycapMark = "\u20E3"

// keycaps lists keycap emoji for options 1-10 and regional letters A-B for options 11-12.
var keycaps = []string{"1" + selector + keycapMark, "2" + selector + keycapMark, "3" + selector + keycapMark, "4" + selector + keycapMark,
	"5" + selector + keycapMark, "6" + selector + keycapMark, "7" + selector + keycapMark, "8" + selector + keycapMark,
	"9" + selector + keycapMark, "\U0001F51F", "\U0001F170" + selector, "\U0001F171" + selector}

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
func (g *Gateway) opened(r *route, approval Approval, text, message, floor string, listOnly bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prompts == nil {
		r.prompts = map[string]*shownPrompt{}
	}
	r.prompts[approval.ID] = &shownPrompt{message: message, text: text, choices: approval.Choices, at: clock(), floor: floor,
		listOnly: listOnly}
}

// silenced reports whether a refusal of from's press or reaction on prompt id stays unposted: from is another bot, or the prompt was
// raised while only listed approvers may approve.
func silenced(r *route, from Person, id string) bool {
	if from.Bot {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	shown := r.prompts[id]
	return shown != nil && shown.listOnly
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
	chat := r.chat()
	before, after := link.split(chat, shown.text), link.split(chat, shown.text+"\n\n"+outcome)
	if len(before) == 0 || len(after) == 0 {
		return
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	// Append the outcome to the final message chunk if it fits without changing earlier chunks; otherwise post it as a follow-up message.
	last, extra := before[len(before)-1], link.split(chat, outcome)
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

// decided forwards a button press on an approval prompt to the agent, updates the prompt message, and acknowledges the press. A
// refusal is told to the person who pressed, unless it is refused silently (silenced).
func (g *Gateway) decided(ctx context.Context, link *Link, r *route, agent Agent, session string, message Message, id, choice string) error {
	quiet := silenced(r, message.From, id)
	_, refusal := g.settleAll(ctx, link, r, agent, session, message.From, []string{id}, approvals.Answer{Choice: choice})
	if quiet {
		refusal = ""
	}
	g.acknowledge(ctx, link, *message.Press, refusal)
	return nil
}

// spoken checks whether message answers pending approval prompts in the chat: a typed /approve or /deny, or a single approval keyword
// for the oldest prompt that offers it.
func (g *Gateway) spoken(ctx context.Context, link *Link, r *route, agent Agent, message Message) bool {
	if g.typedAnswer(ctx, link, r, agent, message) {
		return true
	}
	choice, ok := spokenAnswer(strings.ToLower(strings.TrimSpace(message.Text)))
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
	// A refusal is never posted for another bot, since in a room of bots it would become the next bot's input.
	if refusal := g.settled(ctx, link, r, agent, session, message.From, id, choice); refusal != "" && !message.From.Bot {
		g.brief(ctx, link, r, refusal)
	}
	return true
}

// settled submits a chat answer for one approval prompt, updates the prompt message on success, and returns any rejection text.
func (g *Gateway) settled(ctx context.Context, link *Link, r *route, agent Agent, session string, from Person, id, choice string) string {
	_, refusal := g.settleAll(ctx, link, r, agent, session, from, []string{id}, approvals.Answer{Choice: choice})
	return refusal
}

// settleAll submits one chat answer from from for the approval prompts ids names on r, and returns how many it resolved and the text of
// any rejection. The agent checks who may answer each prompt against the authority it recorded when the prompt was raised; an agent
// that answers several at once (answerAgent) resolves all of them or none, so a member one of them does not answer to settles nothing.
// Each resolved prompt's message is closed with the answer and who gave it.
func (g *Gateway) settleAll(ctx context.Context, link *Link, r *route, agent Agent, session string, from Person, ids []string,
	answer approvals.Answer) (int, string) {
	// Mark the prompts as in flight so concurrent settlement events defer closing them.
	r.mu.Lock()
	floors := make(map[string]string, len(ids))
	for _, id := range ids {
		if !r.prompted[id] {
			r.mu.Unlock()
			return 0, "That prompt is not waiting for an answer here. It was already answered, or someone else must answer it."
		}
	}
	for _, id := range ids {
		if shown := r.prompts[id]; shown != nil {
			floors[id] = shown.floor
			shown.answering = true
		}
	}
	r.mu.Unlock()
	who := strings.TrimSpace(strs.Filled(from.Name, from.ID))
	answer.By = who
	if approvals.Canonical(answer.Choice) == approvals.Deny {
		answer.Choice = approvals.Deny
	}
	answerer := g.answererOf(link, r, from)
	why := ""
	may := func(id string, auth approvals.Authority) bool {
		return mayAnswer(answerer, answer.Choice, floors[id], &why)(auth)
	}
	var resolved []string
	var err error
	switch agent := agent.(type) {
	case answerAgent:
		resolved, err = agent.AnswerCards(ctx, session, ids, answer, may)
	case cardAgent:
		for _, id := range ids {
			if err = agent.ApproveCard(ctx, session, id, answer.Choice, who, func(auth approvals.Authority) bool { return may(id, auth) }); err != nil {
				break
			}
			resolved = append(resolved, id)
		}
	default:
		for _, id := range ids {
			if err = agent.Approve(ctx, session, id, answer.Choice); err != nil {
				break
			}
			resolved = append(resolved, id)
		}
	}
	// A refusal by a prompt's authority says who may answer instead of reporting that nothing waits.
	if err != nil && why != "" {
		err = errors.New(why)
	}
	type closing struct {
		shown   *shownPrompt
		outcome string
	}
	var closed []closing
	r.mu.Lock()
	for _, id := range ids {
		shown := r.prompts[id]
		if shown == nil {
			continue
		}
		shown.answering = false
		switch {
		case slices.Contains(resolved, id):
			if r.prompts[id] == shown {
				delete(r.prompts, id)
			}
			closed = append(closed, closing{shown, answeredOutcome(shown, answer.Choice, who)})
		case shown.settled != "" && r.prompts[id] == shown:
			closed = append(closed, closing{shown, shown.settled})
			delete(r.prompts, id)
		case !r.prompted[id] && !shown.observed && r.prompts[id] == shown:
			closed = append(closed, closing{shown, settledOutcome("")})
			delete(r.prompts, id)
		}
	}
	r.mu.Unlock()
	for _, each := range closed {
		g.shut(ctx, link, r, each.shown, each.outcome)
	}
	if err != nil {
		return len(resolved), strs.Full(err.Error())
	}
	return len(resolved), ""
}

// answeredOutcome is the closing line of a prompt answered with choice by who, naming the choice as the prompt labeled it.
func answeredOutcome(shown *shownPrompt, choice, who string) string {
	label := choice
	for _, known := range shown.choices {
		if known.Value == choice {
			label = known.Label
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
	return outcome + "."
}

// typedAnswer handles /approve [all] [session|always] and /deny [all] [reason] typed in a chat while the agent waits for approval there.
// It answers the oldest waiting prompt, or every one with all, through the same authority check as a button press, and resolves exactly
// the prompts it checked, all of them or none, so a member a prompt does not answer to cannot settle it by typing the command. A deny
// reason (at most denyReasonMost characters) goes to the agent with the answer. Where the agent enforces prompt authority, the typed
// command never reaches the agent's own /approve or /deny, which answer without asking who typed them.
func (g *Gateway) typedAnswer(ctx context.Context, link *Link, r *route, agent Agent, message Message) bool {
	word, rest := command(message.Text)
	if word != "approve" && word != "deny" {
		return false
	}
	answer := approvals.Answer{Choice: approvals.Once}
	if word == "approve" {
		for _, field := range strings.Fields(strings.ToLower(rest)) {
			switch scope := approveScope(field); {
			case field == "all":
				answer.All = true
			case scope == approvals.Always || scope == approvals.Session && answer.Choice != approvals.Always:
				answer.Choice = scope
			}
		}
	} else {
		answer.Choice = approvals.Deny
		reason := strings.TrimSpace(rest)
		if first, after, _ := strings.Cut(reason, " "); strings.EqualFold(first, "all") {
			answer.All, reason = true, strings.TrimSpace(after)
		}
		answer.Reason = strings.TrimSpace(strs.Head(reason, denyReasonMost))
	}
	r.mu.Lock()
	session := r.Session
	ids := slices.DeleteFunc(slices.Clone(r.waiting), func(id string) bool { return !r.prompted[id] })
	r.mu.Unlock()
	_, enforced := agent.(cardAgent)
	if _, all := agent.(answerAgent); all {
		enforced = true
	}
	if len(ids) == 0 {
		if !enforced {
			return false
		}
		nothing := "No command is waiting for your approval."
		if answer.Choice == approvals.Deny {
			nothing = "No command is waiting for your answer."
		}
		g.answerTyped(ctx, link, message, nothing)
		return true
	}
	if !answer.All {
		ids = ids[:1]
	}
	resolved, refusal := g.settleAll(ctx, link, r, agent, session, message.From, ids, answer)
	switch {
	case refusal != "":
		g.answerTyped(ctx, link, message, refusal)
	case resolved > 0:
		g.answerTyped(ctx, link, message, typedConfirmation(answer, resolved))
	}
	return true
}

// answerTyped replies to a typed /approve or /deny for the person who typed it, never to another bot, since in a room of bots the reply
// would become the next bot's input.
func (g *Gateway) answerTyped(ctx context.Context, link *Link, message Message, text string) {
	if message.From.Bot {
		return
	}
	if err := g.reply(ctx, link, message, text, true); err != nil {
		link.Log().Debug().Str("chat", message.Chat.ID).Err(err).Msg("Could not answer a typed approval command")
	}
}

// typedConfirmation is the reply to a typed /approve or /deny that resolved count prompts.
func typedConfirmation(answer approvals.Answer, count int) string {
	if answer.Choice == approvals.Deny {
		said := "✗ Command denied."
		if count != 1 {
			said = "✗ " + strs.Count(count, "command") + " denied."
		}
		if answer.Reason != "" {
			said += " Reason given to the agent: “" + answer.Reason + "”."
		}
		return said
	}
	said := "✓ Command approved."
	if count != 1 {
		said = "✓ " + strs.Count(count, "command") + " approved."
	}
	switch answer.Choice {
	case approvals.Session:
		return said + " Matching commands will run without prompting for this session."
	case approvals.Always:
		return said + " Matching commands will run without prompting permanently."
	}
	return said + " The agent continues."
}
