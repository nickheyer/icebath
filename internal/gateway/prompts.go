package gateway

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Callback data prefixes for prompt buttons.
const (
	pressApproval = "ap"
	pressQuestion = "qu"
)

// ours reports whether data is an internal prompt button payload rather than a plugin action.
func ours(data string) bool {
	kind, _, _ := strings.Cut(data, ":")
	return kind == pressApproval || kind == pressQuestion
}

// approvalPress splits an approval prompt button payload into its approval ID and choice, reporting false for any other payload.
func approvalPress(data string) (approval, choice string, ok bool) {
	parts := strings.Split(data, ":")
	if len(parts) != 3 || parts[0] != pressApproval || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// Approving reports whether data is the payload of an approval prompt button, so a platform that limits approvals to its admins
// can refuse a press before it reaches the gateway.
func Approving(data string) bool {
	_, _, ok := approvalPress(data)
	return ok
}

// prompt posts each pending approval prompt once, using buttons if supported or text instructions otherwise.
func (g *Gateway) prompt(ctx context.Context, f *follow, waiting []Approval) {
	r := f.route
	r.mu.Lock()
	session, shown := r.Session, r.prompted
	live := map[string]bool{}
	var fresh []Approval
	order := make([]string, 0, len(waiting))
	for _, approval := range waiting {
		live[approval.ID] = true
		order = append(order, approval.ID)
		if !shown[approval.ID] {
			fresh = append(fresh, approval)
		}
	}
	r.prompted, r.waiting = live, order
	// Close prompts that are no longer pending and lack an active answer or settle hook.
	var settled []string
	for id, p := range r.prompts {
		if !live[id] && (p == nil || (!p.observed && !p.answering)) {
			settled = append(settled, id)
		}
	}
	r.mu.Unlock()
	for _, id := range settled {
		g.closed(ctx, f.link, r, id, settledOutcome(""))
	}
	agent, hasAgent := g.agent()
	for _, approval := range fresh {
		heading := strs.Filled(approval.Title, "Approval required before running")
		text := "⚠️ **" + heading + "**\n\n```\n" + approval.Command + "\n```"
		if reason := strings.TrimSpace(approval.Reason); reason != "" {
			text += "\n\n" + strs.Full(reason)
		}
		var row []Button
		var words, emojis, paired []string
		conn, err := f.link.connection()
		_, marks := conn.(Reactor)
		buttons := f.link.fit(r.chat()).Buttons
		marks = marks && err == nil && !buttons
		for _, choice := range approval.Choices {
			row = append(row, Button{Label: choice.Label, Data: strings.Join([]string{pressApproval, approval.ID, choice.Value}, ":"),
				Style: answerStyle(choice.Value)})
			word := answerWord(choice.Value)
			if word != "" {
				words = append(words, word)
			}
			if !marks {
				continue
			}
			if emoji := answerMark(conn, choice.Value); emoji != "" {
				emojis = append(emojis, emoji)
				paired = append(paired, emoji+" for "+strs.Filled(word, choice.Label))
			}
		}
		// Apps without buttons accept typed words or reaction emojis (when supported).
		reacts := len(emojis) > 0
		base := text
		if !buttons {
			switch {
			case reacts && len(emojis) == len(words):
				text += "\n\nReply with " + strs.Or(words) + ", or react with " + strs.Or(emojis) + "."
			case reacts:
				text += "\n\nReply with " + strs.Or(words) + ", or react with " + strs.Or(paired) + "."
			default:
				text += "\n\nReply with " + strs.Or(words) + "."
			}
			row = nil
		}
		if wait := approval.Deadline.Sub(clock()); !approval.Deadline.IsZero() && wait > 0 {
			text += "\n\nAutomatically denied if unanswered within " + strs.About(wait) + "."
		}
		// The same prompt worded for an answer typed as a command, posted when the chat app turns the card away (fallback.go).
		typed := ""
		if len(row) > 0 {
			if worded := approvalTyped(base, approval); worded != "" {
				typed = terminal.RedactChat(f.link.Config, worded+strings.TrimPrefix(text, base))
			}
		}
		// Redact secrets from the prompt before posting and save the redacted copy for closing later.
		text = terminal.RedactChat(f.link.Config, text)
		// The agent enforces who may answer an approval from its recorded authority, so the card names no single asker.
		carried, text, outcome := g.posed(ctx, f.link, r, text, row, false, Person{}, typed)
		posted := outcome == cardPosted
		if outcome == cardWaits {
			// The chat app is not connected: the prompt counts as not shown, so it is posted when the session is followed again.
			r.mu.Lock()
			delete(r.prompted, approval.ID)
			r.mu.Unlock()
		}
		g.opened(r, approval, text, carried, g.confirmedCommand(f.link, approval), f.link.Config.GetBool(approvalsconfig.ApproversOnly))
		if hasAgent {
			if cards, ok := agent.(cardAgent); ok {
				if posted {
					cards.RestrictCard(session, approval.ID, false)
				}
				r.mu.Lock()
				if s := r.prompts[approval.ID]; s != nil {
					s.observed = true
				}
				r.mu.Unlock()
				id := approval.ID
				if !cards.ObserveCard(session, id, func(reason string) {
					g.background(func() {
						g.closed(f.link.ctx, f.link, r, id, settledOutcome(reason))
					})
				}) {
					r.mu.Lock()
					if s := r.prompts[id]; s != nil {
						s.observed = false
					}
					r.mu.Unlock()
				}
			}
		}
		if reacts {
			seeded := g.seed(ctx, f.link, r.chat(), carried, emojis)
			r.mu.Lock()
			if shown := r.prompts[approval.ID]; shown != nil {
				shown.seeded = seeded
			}
			r.mu.Unlock()
		}
	}
}

// offer posts markdown with choices formatted as buttons (one per row if >4 choices or >16 runes) or a selection list. In a shared chat
// asker names the person the choices answer to, so chat apps that restrict prompt buttons let only them and admins press them.
func (g *Gateway) offer(ctx context.Context, link *Link, r *route, markdown string, choices []Button, listed bool, asker Person) (carried string,
	posted bool) {
	carried, posted, _ = g.offered(ctx, link, r, markdown, choices, listed, asker)
	return carried, posted
}

// offered is offer that also returns why the prompt was not posted, so a caller can tell a card the chat app certainly did not take
// from one that may have arrived (fallback.go).
func (g *Gateway) offered(ctx context.Context, link *Link, r *route, markdown string, choices []Button, listed bool, asker Person) (carried string,
	posted bool, err error) {
	conn, err := link.connection()
	if err != nil {
		return "", false, err
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	r.mu.Lock()
	chat := r.Chat
	r.mu.Unlock()
	if !shared(chat) {
		asker = Person{}
	}
	parts := link.split(chat, markdown)
	for i, part := range parts {
		out := Outgoing{Text: part}
		switch {
		case i < len(parts)-1 || len(choices) == 0:
		case listed:
			out.List, out.Asker = choices, asker
		default:
			out.Asker = asker
			long := len(choices) > 4
			for _, choice := range choices {
				long = long || len([]rune(choice.Label)) > 16
			}
			if long {
				for _, choice := range choices {
					out.Buttons = append(out.Buttons, []Button{choice})
				}
			} else {
				out.Buttons = [][]Button{choices}
			}
		}
		sent, err := conn.Send(ctx, chat, out)
		if err != nil {
			link.Log().Warn().Err(err).Msg("Failed to post prompt to chat")
			return "", false, err
		}
		// Track the final message ID so it can be edited once answered.
		carried = sent.ID()
	}
	return carried, len(parts) > 0, nil
}

// ask posts pending questions one at a time, or clears active question state when none remain.
func (g *Gateway) ask(ctx context.Context, f *follow, questions *Questions) {
	r := f.route
	r.mu.Lock()
	// A card whose question ends without an answer (it timed out, was withdrawn, or its caller stopped) is retired below.
	pending := r.asking != nil && r.answered < len(r.asking.Questions)
	if questions == nil || len(questions.Questions) == 0 {
		stale := r.card
		r.asking, r.answered, r.card, r.unshown = nil, 0, questionCard{}, false
		r.mu.Unlock()
		g.unkey(ctx, f.link, r)
		if pending {
			g.retire(ctx, f.link, r, stale)
		}
		return
	}
	same := r.asking != nil && r.asking.ID == questions.ID
	// A question that could not be posted while the chat app was not connected is posted once the session is followed again (fallback.go).
	unshown := same && r.unshown
	var stale questionCard
	if !same {
		if pending {
			stale = r.card
		}
		// A new batch answers to the person whose message started the reply that asked it (actors.go).
		r.asking, r.answered, r.questioner, r.card, r.unshown = questions, 0, r.starter, questionCard{}, false
	}
	r.mu.Unlock()
	switch {
	case !same:
		// The text the agent wrote beside its own question is what the person decides on, so it goes first where interim messages are
		// hidden (fallback.go).
		if questions.From == "" {
			g.explained(ctx, f)
		}
		g.unkey(ctx, f.link, r)
		g.retire(ctx, f.link, r, stale)
		g.question(ctx, f.link, r)
	case unshown:
		g.question(ctx, f.link, r)
	}
}

// questionCard is the message a question was posted in and its text, kept so the card of a question that ends unanswered stops
// looking answerable.
type questionCard struct {
	message, text string
}

// questionExpired is the closing line of a question card whose question ended without an answer.
const questionExpired = "No longer waiting: this question ended before an answer arrived."

// retire edits a question card whose question ended unanswered to drop its choices and say so, on chat apps that can edit messages.
func (g *Gateway) retire(ctx context.Context, link *Link, r *route, card questionCard) {
	if card.message == "" {
		return
	}
	g.shut(ctx, link, r, &shownPrompt{message: card.message, text: card.text}, questionExpired)
}

// unkey removes keycap reactions added to the previous question message.
func (g *Gateway) unkey(ctx context.Context, link *Link, r *route) {
	r.mu.Lock()
	message, keyed := r.question, r.keyed
	r.question, r.keyed = "", nil
	r.mu.Unlock()
	g.unseed(ctx, link, r.chat(), message, keyed)
}

// question posts the next unanswered question to the chat.
func (g *Gateway) question(ctx context.Context, link *Link, r *route) {
	r.mu.Lock()
	asking, at := r.asking, r.answered
	r.mu.Unlock()
	if asking == nil || at >= len(asking.Questions) {
		return
	}
	question := asking.Questions[at]
	// Redact secrets and reveal hidden characters in the question and choices.
	asked := tools.Visible(terminal.RedactChat(link.Config, strings.TrimSpace(question.Text)))
	shown := make([]string, len(question.Choices))
	for i, choice := range question.Choices {
		shown[i] = tools.Visible(terminal.RedactChat(link.Config, choice))
	}
	text := "❓ " + asked
	total := len(asking.Questions)
	switch {
	case asking.From != "" && total > 1:
		// Label questions from non-agent sources such as extensions.
		text = fmt.Sprintf("❓ **%s asks, question %d of %d**\n\n%s", strs.Capital(asking.From), at+1, total, asked)
	case asking.From != "":
		text = fmt.Sprintf("❓ **%s asks**\n\n%s", strs.Capital(asking.From), asked)
	case total > 1:
		text = fmt.Sprintf("❓ **Question %d of %d**\n\n%s", at+1, total, asked)
	}
	var choices []Button
	for i, choice := range shown {
		choices = append(choices, Button{Label: choice, Data: strings.Join([]string{pressQuestion, asking.ID, question.ID,
			strconv.Itoa(i)}, ":")})
	}
	// Fall back to a pick list or numbered text choices when buttons are unavailable, too numerous, or too long.
	// Add keycap reactions for single-choice text questions when supported.
	fit := link.fit(r.chat())
	buttons, most, lists := fit.Buttons, fit.MostButtons, fit.Lists
	many := most > 0 && len(question.Choices) > most
	longest := link.Platform.LongestLabel
	long := longest > 0 && slices.ContainsFunc(shown, func(choice string) bool { return displayWidth(choice) > longest })
	// Long choices keep their buttons, labeled with their numbers, when there are few enough: the message lists each in full, since a
	// clipped label cannot be read.
	positional := long && buttons && !question.Multi && !many
	listed := many && lists && !question.Multi && !long
	inText := len(question.Choices) > 0 && (!buttons || question.Multi || long && !positional || many && !listed)
	conn, err := link.connection()
	_, marks := conn.(Reactor)
	var keys []string
	if inText && !question.Multi && err == nil && marks {
		for _, keycap := range keycaps[:min(len(question.Choices), len(keycaps))] {
			if !takes(conn, keycap) {
				break
			}
			keys = append(keys, keycap)
		}
	}
	// Closed questions accept only listed choices.
	own := ", or reply with your own answer."
	if question.Closed {
		own = "."
	}
	base := text
	switch {
	case inText:
		for i, choice := range shown {
			if i < len(keys) {
				text += "\n" + keys[i] + " " + choice
			} else {
				text += fmt.Sprintf("\n%d. %s", i+1, choice)
			}
		}
		switch {
		case question.Multi:
			text += "\n\nReply with the numbers of your choices, such as 1 3" + own
		case len(keys) > 0:
			text += "\n\nReply with the number of your choice or react with it" + own
		default:
			text += "\n\nReply with the number of your choice" + own
		}
		choices = nil
	case positional:
		// Every numbered line stays within the message limit: the question is cut first, then the longest choices lose their middle.
		instruction := "\n\nPick the number of your choice" + own
		limit := 0
		if fit.Limit > 0 {
			limit = max(fit.Limit-fit.Measure(instruction), 1)
		}
		text = choiceText(text, shown, limit, fit.Measure) + instruction
		for i := range choices {
			choices[i].Label = strconv.Itoa(i + 1)
		}
	case len(question.Choices) > 0:
		text += "\n\nPick an option" + own
	case question.Secret:
		text += "\n\nReply with your answer. It is omitted from the session transcript, though still visible in this chat."
	}
	// A card the chat app turns away is posted again as numbered choices; a question that cannot be shown at all goes back to the
	// agent, and one that waits for the chat app to connect is posted when the session is followed again (fallback.go).
	typed := ""
	if len(choices) > 0 {
		typed = questionTyped(base, shown, question)
	}
	carried, text, outcome := g.posed(ctx, link, r, text, choices, listed, questionAsker(r), typed)
	r.mu.Lock()
	current := r.asking == asking
	if current {
		r.card, r.unshown = questionCard{message: carried, text: text}, outcome == cardWaits
	}
	r.mu.Unlock()
	if current && (outcome == cardLost || outcome == cardRefused) {
		g.unasked(ctx, link, r, asking, outcome == cardRefused)
		return
	}
	if len(keys) > 0 && outcome == cardPosted {
		keyed := g.seed(ctx, link, r.chat(), carried, keys)
		r.mu.Lock()
		r.question, r.keyed = carried, keyed
		r.mu.Unlock()
	}
}

// answer submits a user's reply to the active question, returning false if no question is pending or a closed question received a non-choice.
func (g *Gateway) answer(ctx context.Context, link *Link, r *route, agent Agent, message Message) (bool, error) {
	r.mu.Lock()
	asking, at, session := r.asking, r.answered, r.Session
	r.mu.Unlock()
	text := strings.TrimSpace(message.Text)
	if asking == nil || at >= len(asking.Questions) || text == "" || strings.HasPrefix(text, "/") {
		return false, nil
	}
	// Text from someone the question does not answer to is an ordinary message, not an answer (actors.go).
	if g.questionRefusal(link, r, message.From) != "" {
		return false, nil
	}
	question := asking.Questions[at]
	values := []string{text}
	if picked := numbered(text, question.Choices, question.Multi); len(picked) > 0 {
		values = picked
	} else if question.Closed {
		named := slices.IndexFunc(question.Choices, func(choice string) bool { return strings.EqualFold(choice, text) })
		if named < 0 {
			return false, g.answered(ctx, link, r, agent, session, asking, question, nil)
		}
		values = []string{question.Choices[named]}
	}
	return true, g.answered(ctx, link, r, agent, session, asking, question, values)
}

// numbered parses 1-based choice numbers from text, returning nil if any token is invalid or out of range.
func numbered(text string, choices []string, multi bool) []string {
	fields := strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || r == ',' || r == ';' })
	if len(fields) == 0 || len(fields) > 1 && !multi {
		return nil
	}
	var out []string
	for _, field := range fields {
		n, err := strconv.Atoi(strings.TrimSuffix(field, "."))
		if err != nil || n < 1 || n > len(choices) {
			return nil
		}
		out = append(out, choices[n-1])
	}
	return out
}

// answered submits the answer to the agent and advances to the next question.
func (g *Gateway) answered(ctx context.Context, link *Link, r *route, agent Agent, session string, asking *Questions, question Question,
	values []string) error {
	if err := agent.Answer(ctx, session, asking.ID, question.ID, values); err != nil {
		return err
	}
	g.unkey(ctx, link, r)
	r.mu.Lock()
	more := false
	if r.asking == asking {
		r.answered, r.card = r.answered+1, questionCard{}
		more = r.answered < len(asking.Questions)
		if !more {
			r.asking, r.answered = nil, 0
		}
	}
	r.mu.Unlock()
	if more {
		g.question(ctx, link, r)
	}
	return nil
}

// pressed routes a prompt button press to approval handling or question answering.
func (g *Gateway) pressed(ctx context.Context, link *Link, r *route, agent Agent, message Message) error {
	press := *message.Press
	parts := strings.Split(press.Data, ":")
	r.mu.Lock()
	session, asking, at := r.Session, r.asking, r.answered
	r.mu.Unlock()
	approval, choice, approving := approvalPress(press.Data)
	switch {
	case approving:
		return g.decided(ctx, link, r, agent, session, message, approval, choice)
	case len(parts) == 4 && parts[0] == pressQuestion:
		index, err := strconv.Atoi(parts[3])
		if asking == nil || asking.ID != parts[1] || at >= len(asking.Questions) || asking.Questions[at].ID != parts[2] || err != nil ||
			index < 0 || index >= len(asking.Questions[at].Choices) {
			g.acknowledge(ctx, link, press, "This question is no longer waiting for an answer.")
			return nil
		}
		if refusal := g.questionRefusal(link, r, message.From); refusal != "" {
			g.acknowledge(ctx, link, press, refusal)
			return nil
		}
		question := asking.Questions[at]
		if err := g.answered(ctx, link, r, agent, session, asking, question, []string{question.Choices[index]}); err != nil {
			return err
		}
		g.acknowledge(ctx, link, press, "")
		return nil
	}
	g.acknowledge(ctx, link, press, "This button is no longer active.")
	return nil
}
