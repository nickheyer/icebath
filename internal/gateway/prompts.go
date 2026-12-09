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

// Starts of what the buttons under a prompt carry back: an approval's answer, and a choice of a question
const (
	pressApproval = "ap"
	pressQuestion = "qu"
)

// Whether what a pressed button carries is of a button of the host's own, under a prompt, which no registrant answers
func ours(data string) bool {
	kind, _, _ := strings.Cut(data, ":")
	return kind == pressApproval || kind == pressQuestion
}

// prompt posts each waiting approval prompt in the chat once: what would run, why it was flagged, and the accepted answers, as buttons
// where the app has buttons and as answer commands otherwise.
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
	// A prompt that waits no more without having been answered here or observed by a settle hook closes with the fallback notice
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
		heading := strs.Filled(approval.Title, "The agent asks before it runs this")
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
		// An app with no buttons accepts a typed word, and where its messages accept reactions, also an answer's emoji set under the prompt,
		// chosen from the emojis the app accepts. The emojis are listed in word order when every answer has an emoji, otherwise beside each
		// word.
		reacts := len(emojis) > 0
		if !buttons {
			switch {
			case reacts && len(emojis) == len(words):
				text += "\n\nAnswer with " + strs.Or(words) + ", or react with " + strs.Or(emojis) + "."
			case reacts:
				text += "\n\nAnswer with " + strs.Or(words) + ", or react with " + strs.Or(paired) + "."
			default:
				text += "\n\nAnswer with " + strs.Or(words) + "."
			}
			row = nil
		}
		if wait := approval.Deadline.Sub(clock()); !approval.Deadline.IsZero() && wait > 0 {
			text += "\n\nIt counts as denied when no answer comes within " + strs.About(wait) + "."
		}
		// The prompt is text the chat is shown, so a secret its command, reason or title quotes is masked, and it is kept so for when it is
		// closed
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

// Posts text in the chat with a row of choices under it, each choice on a row of its own when there are many or their words are long; or
// with the choices in a list to pick from, for one whose choices are more than the app's buttons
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
			link.Log().Warn().Err(err).Msg("A chat was not asked what its session waits on")
			return "", false
		}
		// The message that carries the choices is the one changed once they were answered
		carried = sent.ID()
	}
	return carried, len(parts) > 0
}

// Asks the chat the questions the agent waits on, one at a time: the first still unanswered is posted with its choices, and what the
// person writes or presses next answers it. No questions waiting forgets those that were asked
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

// Takes the keycaps the bot set under the question asked last off again, the question being answered or no longer waiting
func (g *Gateway) unkey(ctx context.Context, link *Link, r *route) {
	r.mu.Lock()
	message, keyed := r.question, r.keyed
	r.question, r.keyed = "", nil
	r.mu.Unlock()
	g.unseed(ctx, link, r.chat(), message, keyed)
}

// Posts the question the chat is to answer next
func (g *Gateway) question(ctx context.Context, link *Link, r *route) {
	r.mu.Lock()
	asking, at := r.asking, r.answered
	r.mu.Unlock()
	if asking == nil || at >= len(asking.Questions) {
		return
	}
	question := asking.Questions[at]
	// The question and its choices are text the chat is shown for a person to decide on: a secret they quote is masked, and a character
	// that could hide part of them is made visible
	asked := tools.Visible(terminal.RedactChat(link.Config, strings.TrimSpace(question.Text)))
	shown := make([]string, len(question.Choices))
	for i, choice := range question.Choices {
		shown[i] = tools.Visible(terminal.RedactChat(link.Config, choice))
	}
	text := "❓ " + asked
	total := len(asking.Questions)
	switch {
	case asking.From != "" && total > 1:
		// A question another than the agent asks, such as an extension, says whose it is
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
	// When a question has more choices than the app's button limit, the app shows them in a pick list where it has lists, and the text
	// numbers each choice where it has no lists. Every choice is also numbered in the text when one is longer than the app's label limit,
	// so no choice is cut. A single-choice question numbered on an app with message reactions also gets a keycap reaction for each choice,
	// up to the app's limit in a row, and the user can answer by reacting. The other choices are answered by number.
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
	// A closed question accepts only its listed choices, so it does not invite the user's own answer
	own := ", or write your own answer."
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
			text += "\n\nAnswer with the numbers of every choice you pick, such as 1 3" + own
		case len(keys) > 0:
			text += "\n\nAnswer with the number of your choice or react with it" + own
		default:
			text += "\n\nAnswer with the number of your choice" + own
		}
		choices = nil
	case len(question.Choices) > 0:
		text += "\n\nPick one" + own
	case question.Secret:
		text += "\n\nWrite your answer. It is kept out of the session, though this chat still shows it."
	}
	carried, _ := g.offer(ctx, link, r, text, choices, listed)
	if len(keys) > 0 {
		keyed := g.seed(ctx, link, r.chat(), carried, keys)
		r.mu.Lock()
		r.question, r.keyed = carried, keyed
		r.mu.Unlock()
	}
}

// Takes what the user wrote as the answer to the question their chat was asked, when one waits: the choices their numbers name, otherwise
// the text as it is. False when no question waits, so the message goes to the agent as any other, as does anything but a choice written
// under a question that only its choices answer, which then waits no more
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

// Choices the numbers a user wrote name, none when the text is anything but numbers of the choices: one number, or several for a
// question that takes several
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

// Gives the agent the answer to the question and moves the chat on to the next one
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

// What comes of a pressed button: the answer of the approval or the choice of the question it was posted under goes to the agent, and the
// press is answered where the app waits for one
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
			g.acknowledge(ctx, link, press, "That question is no longer waiting for an answer.")
			return nil
		}
		question := asking.Questions[at]
		if err := g.answered(ctx, link, r, agent, session, asking, question, []string{question.Choices[index]}); err != nil {
			return err
		}
		g.acknowledge(ctx, link, press, "")
		return nil
	}
	g.acknowledge(ctx, link, press, "That button does nothing any more.")
	return nil
}
