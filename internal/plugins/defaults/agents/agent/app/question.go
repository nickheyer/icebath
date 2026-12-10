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
	{ID: "agent.question.prev", Context: questionContext, Label: "previous", Doc: "Go to the previous question", Default: []string{"shift+tab"}},
	{ID: "agent.question.skip", Context: questionContext, Label: "skip", Doc: "Skip this question"},
	{ID: "agent.question.type", Context: questionContext, Label: "type", Doc: "Type your own answer in the message box", Default: []string{"o"}},
}

type inquiry struct {
	chat    *chat
	set     *agentv1.Questions
	active  int
	row     int          // Selected row in the active question. The last row starts a typed answer.
	marks   map[int]bool // Checked choices in the active question.
	cursor  int          // Line containing the selected row to keep scrolled visible.
	secret  []rune       // Masked secret input typed directly on the card instead of the prompt.
	caret   [2]int       // Line and column for the terminal cursor after the masked secret.
	typing  bool         // Whether the last render included the secret input row.
	version int          // Incremented whenever question state or answers change.
	drawn   sheetLines   // Cached rendered lines and cursor state for matching version, width, and theme.
	picks   []int        // Choice index per rendered line (-1 if none) for mouse click hit-testing.
	scroll  sheetScroll
}

// maskedRun is the fixed number of mask characters rendered for a submitted secret so its length stays hidden.
const maskedRun = 8

// Title returns the card heading, showing the active question index and external sender when present.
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

// Grabs reports whether a pointer press hits the scrollbar thumb.
func (q *inquiry) Grabs(x, y int) bool { return q.scroll.scroll.Grabs(x, y) }

// Hover highlights the hovered scrollbar region and reports whether hover state changed.
func (q *inquiry) Hover(x, y int) bool { return q.scroll.hover(x, y) }

func (q *inquiry) Key() string               { return q.chat.key + ":question" }
func (q *inquiry) Init() tea.Cmd             { return nil }
func (q *inquiry) Contexts() []string        { return []string{questionContext} }
func (q *inquiry) ClosesItself() bool        { return true }
func (q *inquiry) FitIn(w, h int) (int, int) { return w, min(len(q.lines(w)), h) }

// Card overlay flags protect the question card from accidental key presses, outside clicks, and side wheel scrolling.
func (q *inquiry) Guarded() bool     { return true }
func (q *inquiry) Sticky() bool      { return true }
func (q *inquiry) PassesWheel() bool { return true }

func (q *inquiry) question() *agentv1.Question {
	return q.set.GetQuestions()[q.active]
}

// rows returns the row count for the active question (choices plus the custom answer row, or 1 for secret questions).
func (q *inquiry) rows() int {
	if q.question().GetSecret() {
		return 1
	}
	return len(q.question().GetChoices()) + 1
}

// Answers disables single-key choice shortcuts during secret entry so characters reach the secret buffer.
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

// Typing reports whether keystrokes go into secret text entry rather than row selection or hints.
func (q *inquiry) Typing() bool { return q.question().GetSecret() }

// Hints returns the action hints for the active question, reserving number keys beyond the row count.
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

// open returns the count of unanswered questions.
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
		// Left-clicking a choice row selects it just like pressing its number key.
		if row, ok := pickAt(q.picks, q.scroll.top(), msg.Y); ok && msg.Button == tea.MouseLeft && !q.question().GetSecret() {
			q.version++
			return q, q.choose(row)
		}
	}
	return q, nil
}

// choose toggles a choice in multi-select questions or submits the selected row immediately.
func (q *inquiry) choose(row int) tea.Cmd {
	q.row = row
	if q.question().GetMultiSelect() && q.row < len(q.question().GetChoices()) {
		q.marks[q.row] = !q.marks[q.row]
		return nil
	}
	return q.pick()
}

// pick submits the secret input, switches to the composer for a typed answer, or submits selected choices.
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

// ticked returns the checked choices for a multi-select question.
func (q *inquiry) ticked() []string {
	var picked []string
	for i, choice := range q.question().GetChoices() {
		if q.marks[i] {
			picked = append(picked, choice)
		}
	}
	return picked
}

// show switches to the question at index and restores any previously submitted answer marks.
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

// refresh updates the question set and advances past the active question once it is answered.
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

// lines returns the cached rendered lines for width w, rebuilding only when state, width, or theme changes.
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

// Cursor returns the terminal cursor position after the masked secret input when visible, or nil otherwise.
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

// draw renders all questions and the active question's choices or secret prompt inside width w.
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
		// Sanitize question, choice, and answer text for display while submitting raw choice strings back to the model.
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
			// Wrap one column early so the cursor after the masks stays within the visible row.
			typed := atLead(g.Forward, render.Warm("Hidden answer › ", look)+strings.Repeat(g.Mask, len(q.secret)), max(w-1, 1), nil)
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
		// Keep the bottom line of the selected choice visible in scroll view.
		q.cursor, q.picks = len(lines)+end, append(unpicked(len(lines)), picks...)
		lines = append(lines, offered...)
	}
	return lines
}

func (q *inquiry) View(w, h int) string {
	lines := q.lines(w)
	return q.scroll.view(lines, q.picks, q.cursor, w, h, q.chat.kit.Env.Theme)
}

// inquire attaches, updates, or dismisses the question card based on pending session questions.
func (c *chat) inquire() tea.Cmd {
	set := c.log.questions
	// Read-only windows do not answer session questions.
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

// answering stores question state while the user types a custom answer in the composer.
type answering struct {
	set, question string
	picked        []string
}

// typeAnswer dismisses the card and focuses the composer for a custom answer.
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

// untype cancels custom answer input and restores the question card.
func (c *chat) untype() tea.Cmd {
	c.typing, c.composer.Hint = nil, c.hint()
	return c.inquire()
}

// respond submits an answer (or skips when values is nil) for one question.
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
				c.log.note(failed("Could not send your answer.", err))
			}
			return nil
		}
	})
}

// dismiss cancels all pending questions while preserving submitted answers.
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
				c.log.note(failed("Could not dismiss questions.", err))
			}
			return nil
		}
	})
}
