package app

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const questionContext = "agent.question"

var questionKeys = []keys.Action{
	{ID: "agent.question.toggle", Context: questionContext, Label: "tick", Doc: "Tick or untick the choice", Default: []string{"space"}},
	{ID: "agent.question.next", Context: questionContext, Label: "next", Doc: "Go to the next question", Default: []string{"tab"}},
	{ID: "agent.question.prev", Context: questionContext, Label: "previous", Doc: "Go to the question before", Default: []string{"shift+tab"}},
	{ID: "agent.question.skip", Context: questionContext, Label: "skip", Doc: "Skip this question"},
	{ID: "agent.question.type", Context: questionContext, Label: "type", Doc: "Type your own answer in the message box", Default: []string{"o"}},
}

type inquiry struct {
	chat    *chat
	set     *agentv1.Questions
	active  int
	row     int          // Row under the cursor in the open question. The last row starts a typed answer
	marks   map[int]bool // Ticked choices in the open question
	cursor  int          // Line with the row under the cursor, which the sheet keeps visible
	secret  []rune       // Answer typed so far to a question asking for a secret, which is typed here, masked, rather than in the prompt and its history
	caret   [2]int       // Line and column for the terminal cursor after the masked secret
	typing  bool         // Whether the last drawing shows the secret answer row, where the terminal cursor sits
	version int          // Count that grows with every change to the questions or to their state on the card
	drawn   sheetLines   // Lines and cursor state from the last drawing, reused while the version, width and look stay the same
	picks   []int        // Choice index on each line in the last drawing, or -1 on a line without a choice, so a click picks the choice under the pointer
	scroll  sheetScroll
}

// maskedRun is the number of mask marks a locked secret shows regardless of its length, so its length is kept from view.
const maskedRun = 8

// Returns the card heading: the open question number out of the total, and the asker when someone other than the agent asks, such as an
// extension
func (q *inquiry) Title() string {
	title := "Question"
	if len(q.set.GetQuestions()) > 1 {
		title = fmt.Sprintf("Question %d of %d", q.active+1, len(q.set.GetQuestions()))
	}
	if from := safeLine(q.set.GetFrom()); from != "" {
		return title + " from " + from
	}
	return title
}

// Grabs reports whether a press on the cell grabs the thumb on the sheet's scrollbar, so the drag moves the thumb.
func (q *inquiry) Grabs(x, y int) bool { return q.scroll.scroll.Grabs(x, y) }

// Hover lights the part of the sheet's scrollbar under the pointer and reports whether that changed.
func (q *inquiry) Hover(x, y int) bool { return q.scroll.hover(x, y) }

func (q *inquiry) Key() string               { return q.chat.key + ":question" }
func (q *inquiry) Init() tea.Cmd             { return nil }
func (q *inquiry) Contexts() []string        { return []string{questionContext} }
func (q *inquiry) ClosesItself() bool        { return true }
func (q *inquiry) FitIn(w, h int) (int, int) { return w, min(len(q.lines(w)), h) }

// The questions show over everything while their window is open nowhere. They came up on their own, so they hold their answer keys back a
// moment after they appear and while typing continues, they stay through a click elsewhere until they are answered, and the wheel turned
// beside them scrolls the window under the pointer, the same way alpha's prompts behave
func (q *inquiry) Guarded() bool     { return true }
func (q *inquiry) Sticky() bool      { return true }
func (q *inquiry) PassesWheel() bool { return true }

func (q *inquiry) question() *agentv1.Question {
	return q.set.GetQuestions()[q.active]
}

// Counts the open question's rows: its choices, then the row for typing an answer. A secret question has only the typing row
func (q *inquiry) rows() int {
	if q.question().GetSecret() {
		return 1
	}
	return len(q.question().GetChoices()) + 1
}

// A secret is typed into the card itself, so the keys of picking choices are left to it as typed
func (q *inquiry) Answers(action string) bool {
	if !q.question().GetSecret() {
		return true
	}
	switch action {
	case "agent.question.toggle", "agent.question.skip", "agent.question.type":
		return false
	}
	return true
}

// Typing reports whether typed characters go into the card's own text, which they do while the open question asks for a secret. Number keys
// type then, so they neither pick a row nor press a button.
func (q *inquiry) Typing() bool { return q.question().GetSecret() }

// Hints returns the questions' buttons: what enter does on the row under the cursor, ticking the choice when the question accepts several,
// the next question, skipping this one and dismissing them all. A button without enter, esc, y or n takes a number past the question's
// numbered rows (keyed), so no button shows a row's number.
func (q *inquiry) Hints() []wm.Hint {
	answer := "answer"
	if q.open() == 1 {
		answer = "answer and send"
	}
	if !q.question().GetSecret() && q.row == len(q.question().GetChoices()) {
		answer = "type"
	}
	hints := []wm.Hint{{Action: "palette.pick", Label: answer}}
	if q.question().GetSecret() {
		return append(hints, wm.Hint{Label: "empty skips"}, wm.Hint{Action: "palette.close", Label: "dismiss all"})
	}
	if q.question().GetMultiSelect() && q.row < len(q.question().GetChoices()) {
		hints = append(hints, wm.Hint{Action: "agent.question.toggle"})
	}
	if len(q.set.GetQuestions()) > 1 {
		hints = append(hints, wm.Hint{Action: "agent.question.next"})
	}
	hints = append(hints, wm.Hint{Action: "agent.question.skip"}, wm.Hint{Action: "palette.close", Label: "dismiss all"})
	return keyed(q.chat.kit.Env.Keys, q.rows(), hints)
}

// Questions still without an answer
func (q *inquiry) open() int {
	count := 0
	for _, question := range q.set.GetQuestions() {
		if _, ok := q.set.GetAnswers()[question.GetId()]; !ok {
			count++
		}
	}
	return count
}

func (q *inquiry) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if q.scroll.mouse(msg) {
		return q, nil
	}
	switch msg := msg.(type) {
	case wm.ActionMsg:
		if q.scroll.act(msg.ID) {
			return q, nil
		}
		q.version++
		switch msg.ID {
		case "palette.up":
			q.row = (q.row - 1 + q.rows()) % q.rows()
		case "palette.down":
			q.row = (q.row + 1) % q.rows()
		case "agent.question.next":
			q.show(q.active + 1)
		case "agent.question.prev":
			q.show(q.active - 1)
		case "agent.question.toggle":
			if q.question().GetMultiSelect() && q.row < len(q.question().GetChoices()) {
				q.marks[q.row] = !q.marks[q.row]
			}
		case "agent.question.skip":
			return q, q.chat.respond(q.set.GetId(), q.question().GetId(), nil)
		case "agent.question.type":
			return q, q.chat.typeAnswer(q.ticked())
		case "palette.pick":
			return q, q.pick()
		case "palette.close":
			return q, q.chat.dismiss(q.set.GetId())
		}
	case tea.KeyPressMsg:
		q.version++
		if q.question().GetSecret() {
			switch msg.String() {
			case "backspace":
				if len(q.secret) > 0 {
					q.secret = q.secret[:len(q.secret)-1]
				}
			case "ctrl+u":
				q.secret = nil
			default:
				q.secret = append(q.secret, []rune(msg.Text)...)
			}
			return q, nil
		}
		if n, err := strconv.Atoi(msg.String()); err == nil && n >= 1 && n <= q.rows() {
			return q, q.choose(n - 1)
		}
	case tea.MouseClickMsg:
		// A click on a choice takes it, like its number key
		if row, ok := pickAt(q.picks, q.scroll.top(), msg.Y); ok && msg.Button == tea.MouseLeft && !q.question().GetSecret() {
			q.version++
			return q, q.choose(row)
		}
	}
	return q, nil
}

// choose takes the choice on a row: it ticks or unticks a choice of a question that takes several, and otherwise picks the row.
func (q *inquiry) choose(row int) tea.Cmd {
	q.row = row
	if q.question().GetMultiSelect() && q.row < len(q.question().GetChoices()) {
		q.marks[q.row] = !q.marks[q.row]
		return nil
	}
	return q.pick()
}

// Locks the choice under the cursor, or every ticked choice, or goes to the prompt to type an answer. A secret is locked exactly as typed,
// and an empty secret skips the question
func (q *inquiry) pick() tea.Cmd {
	if q.question().GetSecret() {
		secret := string(q.secret)
		q.secret = nil
		return q.chat.respond(q.set.GetId(), q.question().GetId(), []string{secret})
	}
	choices := q.question().GetChoices()
	if q.row == len(choices) {
		return q.chat.typeAnswer(q.ticked())
	}
	picked := q.ticked()
	if len(picked) == 0 {
		picked = []string{choices[q.row]}
	}
	return q.chat.respond(q.set.GetId(), q.question().GetId(), picked)
}

// Choices ticked on a question that takes several
func (q *inquiry) ticked() []string {
	var picked []string
	for i, choice := range q.question().GetChoices() {
		if q.marks[i] {
			picked = append(picked, choice)
		}
	}
	return picked
}

// Opens the question at index and puts its locked answer back on the rows
func (q *inquiry) show(index int) {
	count := len(q.set.GetQuestions())
	q.active = (index%count + count) % count
	q.row, q.marks, q.secret = 0, map[int]bool{}, nil
	q.version++
	question := q.question()
	answer, ok := q.set.GetAnswers()[question.GetId()]
	if !ok {
		return
	}
	for _, value := range answer.GetValues() {
		if at := slices.Index(question.GetChoices(), value); at >= 0 {
			q.row = at
			if question.GetMultiSelect() {
				q.marks[at] = true
			}
		}
	}
}

// Takes the current question set. When the open question has a locked answer, the card moves to the first question that is still open
func (q *inquiry) refresh(set *agentv1.Questions) {
	if q.set != set {
		q.set = set
		q.version++
	}
	if _, answered := set.GetAnswers()[q.question().GetId()]; !answered {
		return
	}
	for i, question := range set.GetQuestions() {
		if _, answered := set.GetAnswers()[question.GetId()]; !answered {
			q.show(i)
			return
		}
	}
}

// lines returns the questions' lines at the width, drawn again only when the questions, their state, the width or the look changed.
func (q *inquiry) lines(w int) []string {
	now := sheetLines{version: q.version, width: w, look: q.chat.kit.Env.Theme.ID()}
	if q.drawn.holds(now) {
		q.cursor, q.picks, q.caret, q.typing = q.drawn.cursor, q.drawn.picks, q.drawn.caret, q.drawn.typing
		return q.drawn.lines
	}
	now.lines = q.draw(w)
	now.cursor, now.picks, now.caret, now.typing = q.cursor, q.picks, q.caret, q.typing
	q.drawn = now
	return now.lines
}

// Cursor returns the terminal's cursor right after the masked secret while a question asks for one, in the sheet's coordinates, and nil
// otherwise or while that row is out of view.
func (q *inquiry) Cursor() *tea.Cursor {
	if !q.typing || !q.question().GetSecret() {
		return nil
	}
	y := q.caret[0] - q.scroll.top()
	if y < 0 || y >= q.scroll.scroll.Bar().Height {
		return nil
	}
	return tea.NewCursor(q.caret[1], y)
}

// draw returns the questions' rows in a sheet w columns wide, each question a block space.Gap rows apart from the next: its mark in the
// mark column and its text at space.Lead, then a gap and its answer, and for the open question its choices, each a block apart, with the
// cursor in the mark column. The text ends at the sheet's last text column.
func (q *inquiry) draw(w int) []string {
	w = lineWidth(w)
	q.picks, q.typing = nil, false
	look := q.chat.kit.Env.Theme
	g := look.Glyphs
	paint := func(tint func(string, theme.Theme) string) func(string) string {
		return func(text string) string { return tint(text, look) }
	}
	var lines []string
	for i, question := range q.set.GetQuestions() {
		if i > 0 {
			lines = append(lines, make([]string, space.Gap)...)
		}
		answer, answered := q.set.GetAnswers()[question.GetId()]
		mark := g.Bullet
		switch {
		case answered:
			mark = g.Check
		case i == q.active:
			mark = g.Forward
		}
		tint := paint(render.Dim)
		if i == q.active {
			tint = paint(render.Heading)
		}
		// The question, its choices and the answers given are a model's or a user's words, so what is drawn of them goes through safe and
		// safeLine, while an answer sent back keeps the choice as the model wrote it
		lines = append(lines, atLead(tint(mark), safe(question.GetText()), w, tint)...)
		if answered {
			text, tint := "Skipped", paint(render.Dim)
			if values := answer.GetValues(); len(values) > 0 {
				shown := make([]string, len(values))
				for k, value := range values {
					shown[k] = safeLine(value)
				}
				text, tint = strings.Join(shown, ", "), paint(render.Good)
				if question.GetSecret() {
					text = strings.Repeat(g.Mask, maskedRun)
				}
			}
			lines = append(append(lines, make([]string, space.Gap)...), atLead("", text, w, tint)...)
		}
		if i != q.active {
			continue
		}
		lines = append(lines, make([]string, space.Gap)...)
		if question.GetSecret() {
			// The row wraps a column short of the last text column, so the cursor after the masks always has its cell on the last row
			typed := atLead(g.Forward, render.Warm("Your answer, kept hidden › ", look)+strings.Repeat(g.Mask, len(q.secret)), max(w-1, 1), nil)
			lines = append(lines, typed...)
			q.cursor = len(lines) - 1
			q.caret, q.typing = [2]int{q.cursor, ansi.StringWidth(typed[len(typed)-1])}, true
			continue
		}
		label := "Type your answer ›"
		if len(question.GetChoices()) > 0 {
			label = "Something else: type your answer ›"
		}
		labels := append(slices.Clone(question.GetChoices()), label)
		for r := range question.GetChoices() {
			labels[r] = safeLine(labels[r])
			if question.GetMultiSelect() {
				box := g.Todo
				if q.marks[r] {
					box = g.Done
				}
				labels[r] = markCell(box) + labels[r]
			}
		}
		offered, picks, end := choices(labels, q.row, w, look)
		// The selected choice's last row stays visible, so the whole choice shows
		q.cursor, q.picks = len(lines)+end, append(unpicked(len(lines)), picks...)
		lines = append(lines, offered...)
	}
	return lines
}

func (q *inquiry) View(w, h int) string {
	lines := q.lines(w)
	return q.scroll.view(lines, q.picks, q.cursor, w, h, q.chat.kit.Env.Theme)
}

// Shows the pending agent questions in place of the prompt, updates the open card while answers come in, and removes the card once the
// questions are settled
func (c *chat) inquire() tea.Cmd {
	set := c.log.questions
	// A window that may not write to its session does not answer for it. The terminal that runs the session asks the questions there
	if c.readOnly() {
		set = nil
	}
	if set == nil && c.typing != nil {
		c.typing, c.composer.Hint = nil, c.hint()
	}
	if set != nil && c.typing != nil && c.typing.set == set.GetId() {
		return nil
	}
	if c.inquiry != nil && set != nil && c.inquiry.set.GetId() == set.GetId() {
		c.inquiry.refresh(set)
		return nil
	}
	var cmds []tea.Cmd
	if c.inquiry != nil {
		cmds = append(cmds, c.kit.WM.DismissCard(c.inquiry))
		c.inquiry = nil
	}
	if set == nil || len(set.GetQuestions()) == 0 {
		return tea.Batch(cmds...)
	}
	c.inquiry = &inquiry{chat: c, set: set, marks: map[int]bool{}}
	c.inquiry.refresh(set)
	return tea.Batch(append(cmds, c.kit.WM.Attach(c, c.inquiry))...)
}

// Answer being typed in the prompt, with the choices ticked before
type answering struct {
	set, question string
	picked        []string
}

// Moves the answer to the prompt. The questions come back once the user sends the answer or leaves it empty
func (c *chat) typeAnswer(picked []string) tea.Cmd {
	q := c.inquiry
	if q == nil {
		return nil
	}
	c.typing = &answering{set: q.set.GetId(), question: q.question().GetId(), picked: picked}
	c.composer.Hint = "Your answer: " + safeLine(q.question().GetText())
	c.inquiry = nil
	return c.kit.WM.DismissCard(q)
}

// Leaves the typed answer and goes back to the questions
func (c *chat) untype() tea.Cmd {
	c.typing, c.composer.Hint = nil, c.hint()
	return c.inquire()
}

// Locks an answer to one question. Nil values skip the question
func (c *chat) respond(set, question string, values []string) tea.Cmd {
	if c.readOnly() {
		return nil
	}
	id, on := c.id, c.on()
	sending := c.await("Sending your answer...")
	return tui.Async(func() func() tea.Cmd {
		_, err := c.desk.agents.Answer(c.kit.Env.Ctx, &agentv1.AnswerRequest{SessionId: id, Id: set, QuestionId: question, Answer: &agentv1.Answer{Values: values},
			Profile: on})
		return func() tea.Cmd {
			sending()
			if err != nil {
				c.log.note(failed("Your answer was not sent.", err))
			}
			return nil
		}
	})
}

// Dismisses the questions and keeps the answers locked so far
func (c *chat) dismiss(set string) tea.Cmd {
	if c.readOnly() {
		return nil
	}
	id, on := c.id, c.on()
	dismissing := c.await("Dismissing the questions...")
	return tui.Async(func() func() tea.Cmd {
		_, err := c.desk.agents.Dismiss(c.kit.Env.Ctx, &agentv1.DismissRequest{SessionId: id, Id: set, Profile: on})
		return func() tea.Cmd {
			dismissing()
			if err != nil {
				c.log.note(failed("The questions are still open.", err))
			}
			return nil
		}
	})
}
