package gateway

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// prompt posts each pending approval prompt once, using buttons if supported or text instructions otherwise.
func (g *Gateway) prompt(ctx context.Context, f *follow, waiting []Approval) {
	r := f.route
	r.mu.Lock()
	session, shown := r.Session, r.prompted
	live := map[string]bool{}
	var fresh []Approval
	for _, approval := range waiting {
		live[approval.ID] = true
		if !shown[approval.ID] {
			fresh = append(fresh, approval)
		}
	}
	r.prompted = live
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
		buttons, _, _ := f.link.Platform.choices(f.link.Config)
		marks = marks && err == nil && !buttons
		for _, choice := range approval.Choices {
			row = append(row, Button{Label: choice.Label, Data: strings.Join([]string{pressApproval, approval.ID, choice.Value}, ":"),
				Style: answerStyles[choice.Value]})
			word := answerWords[choice.Value]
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
		// Redact secrets from the prompt before posting and save the redacted copy for closing later.
		text = terminal.RedactChat(f.link.Config, text)
		carried, posted := g.offer(ctx, f.link, r, text, row, false)
		g.opened(r, approval, text, carried)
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

// offer posts markdown with choices formatted as buttons (one per row if >4 choices or >16 runes) or a selection list.
func (g *Gateway) offer(ctx context.Context, link *Link, r *route, markdown string, choices []Button, listed bool) (carried string, posted bool) {
	conn, err := link.connection()
	if err != nil {
		return "", false
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	parts := link.split(markdown)
	for i, part := range parts {
		out := Outgoing{Text: part}
		switch {
		case i < len(parts)-1 || len(choices) == 0:
		case listed:
			out.List = choices
		default:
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
		sent, err := conn.Send(ctx, r.chat(), out)
		if err != nil {
			link.Log().Warn().Err(err).Msg("Failed to post prompt to chat")
			return "", false
		}
		// Track the final message ID so it can be edited once answered.
		carried = sent.ID()
	}
	return carried, len(parts) > 0
}

// ask posts pending questions one at a time, or clears active question state when none remain.
func (g *Gateway) ask(ctx context.Context, f *follow, questions *Questions) {
	r := f.route
	r.mu.Lock()
	if questions == nil || len(questions.Questions) == 0 {
		r.asking, r.answered = nil, 0
		r.mu.Unlock()
		g.unkey(ctx, f.link, r)
		return
	}
	same := r.asking != nil && r.asking.ID == questions.ID
	if !same {
		r.asking, r.answered = questions, 0
	}
	r.mu.Unlock()
	if !same {
		g.unkey(ctx, f.link, r)
		g.question(ctx, f.link, r)
	}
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
	buttons, most, lists := link.Platform.choices(link.Config)
	many := most > 0 && len(question.Choices) > most
	longest := link.Platform.LongestLabel
	long := longest > 0 && slices.ContainsFunc(shown, func(choice string) bool { return utf8.RuneCountInString(choice) > longest })
	listed := many && lists && !question.Multi && !long
	inText := len(question.Choices) > 0 && (!buttons || question.Multi || long || many && !listed)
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
	case len(question.Choices) > 0:
		text += "\n\nPick an option" + own
	case question.Secret:
		text += "\n\nReply with your answer. It is omitted from the session transcript, though still visible in this chat."
	}
	carried, _ := g.offer(ctx, link, r, text, choices, listed)
	if len(keys) > 0 {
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
		r.answered++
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
	switch {
	case len(parts) == 3 && parts[0] == pressApproval:
		return g.decided(ctx, link, r, agent, session, message, parts[1], parts[2])
	case len(parts) == 4 && parts[0] == pressQuestion:
		index, err := strconv.Atoi(parts[3])
		if asking == nil || asking.ID != parts[1] || at >= len(asking.Questions) || asking.Questions[at].ID != parts[2] || err != nil ||
			index < 0 || index >= len(asking.Questions[at].Choices) {
			g.acknowledge(ctx, link, press, "This question is no longer waiting for an answer.")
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
