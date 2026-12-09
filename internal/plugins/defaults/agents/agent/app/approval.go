package app

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const approvalContext = "agent.approval"

var approvalKeys = []keys.Action{
	{ID: "agent.approve", Context: approvalContext, Label: "allow once", Doc: "Allow this command once", Default: []string{"y"}},
	{ID: "agent.deny", Context: approvalContext, Label: "deny", Doc: "Deny this command", Default: []string{"n"}},
	{ID: "agent.approve.session", Context: approvalContext, Label: "allow session", Doc: "Allow commands like this for the rest of the session"},
	{ID: "agent.approve.always", Context: approvalContext, Label: "always allow", Doc: "Always allow commands like this, without asking"},
	{ID: "agent.approval.page", Context: approvalContext, Label: "next page", Doc: "Scroll a long question down a page", Default: []string{"v", "V"}},
	{ID: "agent.approval.top", Context: approvalContext, Label: "top", Doc: "Go back to the top of a long question", Default: []string{"g", "home"}, Quiet: true},
	{ID: "agent.approval.down", Context: approvalContext, Label: "move down", Doc: "Move to the next answer", Default: []string{"j"}, Quiet: true},
	{ID: "agent.approval.up", Context: approvalContext, Label: "move up", Doc: "Move to the answer before", Default: []string{"k"}, Quiet: true},
	{ID: "agent.approval.scroll.down", Context: approvalContext, Label: "scroll down", Doc: "Scroll the session behind the question down a page", Default: []string{"pgdown"}, Quiet: true},
	{ID: "agent.approval.scroll.up", Context: approvalContext, Label: "scroll up", Doc: "Scroll the session behind the question up a page", Default: []string{"pgup"}, Quiet: true},
	{ID: "agent.yolo", Context: keys.Session, Label: "skip approvals", Doc: "Run commands without asking in this session, or ask again"},
}

// Flag reason, full command, and answers
type approval struct {
	chat    *chat
	request *agentv1.Approval

	waiting int // Prompts waiting, this one the oldest
	// Row under the cursor: a choice, or the last row to tell the agent what to do
	row int
	// Line of the row under the cursor, kept visible
	cursor int
	// version counts every change to the prompt or to its state, and drawn keeps its lines as last drawn together with the inputs used to
	// draw them
	version int
	drawn   sheetLines
	// picks has the answer on each line of the last drawing, -1 for a line without an answer, so a click picks the answer under the pointer
	picks  []int
	scroll sheetScroll
}

// sheetLines has a sheet's last drawn lines and their inputs: the sheet's change count, the width, the look and whether a named deadline
// passed, with the highlighted answer's last line and the answer on each line, and for a question asking for a secret the cursor's line and
// column after the masks.
type sheetLines struct {
	version, width int
	look           theme.ID
	late           bool
	lines          []string
	cursor         int
	picks          []int
	caret          [2]int
	typing         bool
}

// Whether the lines were drawn for all of what they show now
func (s sheetLines) holds(now sheetLines) bool {
	return s.lines != nil && s.version == now.version && s.width == now.width && s.look == now.look && s.late == now.late
}

// sheetScroll scrolls a sheet's lines beside the sheet's scrollbar, in the rail at the sheet's right edge while the sheet is wide enough for
// one. As the cursor moves, the answer under the cursor stays visible.
type sheetScroll struct {
	scroll toolsapp.Scroller
	// kept is the cursor's line that the sheet last made visible. The sheet follows the cursor only when the cursor moves, so the wheel and
	// the scrollbar can move it elsewhere.
	kept  int
	turns *wheel.Wheel
}

// view returns the sheet's visible rows, h rows w columns wide: the lines from the first visible line, beside the scrollbar. When the cursor
// moved since the last view, the sheet scrolls just enough to show the cursor's answer, from its first line to the cursor's line, which is
// its last. A cursor below 0 has nothing to keep visible.
func (s *sheetScroll) view(lines []string, picks []int, cursor, w, h int, t theme.Theme) string {
	if cursor >= 0 && cursor != s.kept {
		s.kept = cursor
		first := cursor
		for cursor < len(picks) && first > 0 && picks[first-1] >= 0 && picks[first-1] == picks[cursor] {
			first--
		}
		s.scroll.Reveal(first, cursor, h)
	}
	if lineWidth(w) < w {
		return strings.Join(s.scroll.Lay(lines, 0, 0, w, h, "", "", nil, t), "\n")
	}
	return strings.Join(s.scroll.Bare(lines, 0, 0, w, h), "\n")
}

// act pages the sheet for the paging keys and reports whether the action was one of them.
func (s *sheetScroll) act(id string) bool {
	switch id {
	case "palette.page.up":
		s.scroll.Scroll(-s.scroll.Page())
	case "palette.page.down":
		s.scroll.Scroll(s.scroll.Page())
	default:
		return false
	}
	return true
}

// top returns the first visible line.
func (s *sheetScroll) top() int { return s.scroll.Top() }

// page scrolls the lines down a page, and back to the first page after the last page.
func (s *sheetScroll) page() {
	if !s.scroll.Scroll(s.scroll.Page()) {
		s.scroll.ScrollTo(0)
	}
}

// mouse scrolls the sheet for a mouse message. A wheel turn scrolls a row, a press on a cap pages, a press on the track grabs the thumb, and
// a drag moves the grabbed thumb until the button comes up. It reports whether it took the message, so a press that it took does not pick an
// answer.
func (s *sheetScroll) mouse(msg tea.Msg) bool {
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		dir := 0
		switch msg.Button {
		case tea.MouseWheelUp:
			dir = -1
		case tea.MouseWheelDown:
			dir = 1
		}
		if dir != 0 {
			if s.turns == nil {
				s.turns = wheel.New()
			}
			fine := msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0
			if step := s.turns.Step(dir, fine, time.Now()); step != 0 {
				s.scroll.Scroll(step)
			}
		}
		return true
	case tea.MouseClickMsg:
		return msg.Button == tea.MouseLeft && s.scroll.Press(msg.X, msg.Y)
	case tea.MouseMotionMsg:
		return s.scroll.Drag(msg.Y, msg.Button != tea.MouseNone)
	case tea.MouseReleaseMsg:
		s.scroll.Release()
		return true
	}
	return false
}

// hover puts the pointer on the sheet's cell x, y and reports whether the scrollbar's lit part changed.
func (s *sheetScroll) hover(x, y int) bool { return s.scroll.Hover(x, y) }

func newApproval(c *chat, request *agentv1.Approval, waiting int) *approval {
	a := &approval{chat: c, request: request, waiting: waiting}
	a.row = max(slices.IndexFunc(request.GetChoices(), func(choice *agentv1.Choice) bool { return choice.GetValue() == "deny" }), 0)
	return a
}

func (a *approval) Title() string {
	title := "Allow the agent to run this?"
	if asked := safeLine(a.request.GetTitle()); asked != "" {
		title = asked
	}
	if a.waiting > 1 {
		title += fmt.Sprintf(" · 1 of %d", a.waiting)
	}
	return title
}

// Grabs reports whether a press on the cell grabs the thumb on the sheet's scrollbar, so the drag moves the thumb.
func (a *approval) Grabs(x, y int) bool { return a.scroll.scroll.Grabs(x, y) }

// Hover lights the part of the sheet's scrollbar under the pointer and reports whether that changed.
func (a *approval) Hover(x, y int) bool { return a.scroll.hover(x, y) }

func (a *approval) Key() string               { return a.chat.key + ":approval" }
func (a *approval) Init() tea.Cmd             { return nil }
func (a *approval) Contexts() []string        { return []string{approvalContext} }
func (a *approval) ClosesItself() bool        { return true }
func (a *approval) FitIn(w, h int) (int, int) { return w, min(len(a.lines(w)), h) }

// The prompt shows over everything while its window is open nowhere: it came up on its own, so it holds its answer keys back a moment
// after it appears and while typing continues, it stays through a click elsewhere until it is answered, and the wheel turned beside it
// scrolls the window under the pointer, the same way alpha's prompts behave
func (a *approval) Guarded() bool     { return true }
func (a *approval) Sticky() bool      { return true }
func (a *approval) PassesWheel() bool { return true }

// Count of rows for the cursor: the choices, then telling the agent what to do
func (a *approval) rows() int {
	return len(a.request.GetChoices()) + 1
}

func (a *approval) offers(value string) bool {
	return slices.ContainsFunc(a.request.GetChoices(), func(choice *agentv1.Choice) bool { return choice.GetValue() == value })
}

// Answers the prompt takes by their value, with each answer's key and the word its button says
var answers = []struct{ value, action, verb string }{
	{"once", "agent.approve", "allow once"},
	{"session", "agent.approve.session", "allow session"},
	{"always", "agent.approve.always", "always allow"},
	{"deny", "agent.deny", "deny"},
}

// Hints returns the prompt's buttons: what enter does on the row under the cursor, then every other answer that the prompt takes, then
// going to the prompt to tell the agent what to do instead, each once. An answer's button shows y or n when its action has that key, and
// otherwise the answer's row number, so the number on the button is the number in front of the answer.
func (a *approval) Hints() []wm.Hint {
	km := a.chat.kit.Env.Keys
	choices := a.request.GetChoices()
	picked := ""
	if a.row < len(choices) {
		picked = choices[a.row].GetValue()
	}
	enter := wm.Hint{Action: "palette.pick", Label: "reply"}
	if picked != "" {
		enter.Label = "answer"
	}
	for _, answer := range answers {
		if answer.value == picked {
			enter.Label = answer.verb
		}
	}
	hints := []wm.Hint{enter}
	for _, answer := range answers {
		at := slices.IndexFunc(choices, func(choice *agentv1.Choice) bool { return choice.GetValue() == answer.value })
		if answer.value == picked || at < 0 {
			continue
		}
		hints = append(hints, wm.Hint{Action: answer.action, Key: rowKey(at + 1)})
	}
	if picked != "" {
		hints = append(hints, wm.Hint{Action: "palette.close", Label: "reply"})
	}
	return keyed(km, a.rows(), hints)
}

func (a *approval) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if a.scroll.mouse(msg) {
		return a, nil
	}
	switch msg := msg.(type) {
	case wm.ActionMsg:
		a.version++
		switch msg.ID {
		case "palette.up", "agent.approval.up":
			a.row = (a.row - 1 + a.rows()) % a.rows()
		case "palette.down", "agent.approval.down":
			a.row = (a.row + 1) % a.rows()
		case "agent.approval.top":
			a.scroll.scroll.ScrollTo(0)
		case "agent.approval.scroll.up":
			return a, a.chat.action("session.scroll.up")
		case "agent.approval.scroll.down":
			return a, a.chat.action("session.scroll.down")
		case "palette.pick":
			return a, a.pick()
		case "agent.approve":
			return a, a.choose("once")
		case "agent.approve.session":
			return a, a.choose("session")
		case "agent.approve.always":
			return a, a.choose("always")
		case "agent.deny":
			return a, a.choose("deny")
		case "agent.approval.page":
			a.scroll.page()
		case "palette.close":
			return a, a.chat.reply()
		}
	case tea.KeyPressMsg:
		if n, err := strconv.Atoi(msg.String()); err == nil && n >= 1 && n <= a.rows() {
			a.row, a.version = n-1, a.version+1
			return a, a.pick()
		}
	case tea.MouseClickMsg:
		// A click on an answer picks it, like its number key
		if row, ok := pickAt(a.picks, a.scroll.top(), msg.Y); ok && msg.Button == tea.MouseLeft {
			a.row, a.version = row, a.version+1
			return a, a.pick()
		}
	}
	return a, nil
}

// Answers with the row under the cursor, or goes to the prompt to tell the agent what to do instead
func (a *approval) pick() tea.Cmd {
	choices := a.request.GetChoices()
	if a.row >= len(choices) {
		return a.chat.reply()
	}
	return a.choose(choices[a.row].GetValue())
}

// Answers with the choice when the prompt takes it
func (a *approval) choose(value string) tea.Cmd {
	if !a.offers(value) {
		return nil
	}
	scope := map[string]agentv1.ApprovalScope{"once": agentv1.ApprovalScope_APPROVAL_SCOPE_ONCE, "session": agentv1.ApprovalScope_APPROVAL_SCOPE_SESSION,
		"always": agentv1.ApprovalScope_APPROVAL_SCOPE_ALWAYS}[value]
	return a.chat.decide(a.request.GetId(), scope, "")
}

// choiceRows lays out one numbered answer in a sheet: the cursor in the mark column while the answer is under it, the number at space.Lead
// set right in the widest number's room, and the label render.ColumnGap columns after it, wrapped under itself. The answer under the cursor
// is painted warm.
func choiceRows(number, count int, label string, picked bool, w int, look theme.Theme) []string {
	mark, paint := "", func(text string) string { return text }
	if picked {
		mark, paint = look.Glyphs.Forward, func(text string) string { return render.Warm(text, look) }
	}
	digits := strconv.Itoa(number)
	head := markCell(mark) + paint(strings.Repeat(" ", len(strconv.Itoa(count))-len(digits))+digits) + strings.Repeat(" ", render.ColumnGap)
	return hanging(head, label, w, paint)
}

// choices lays out a sheet's numbered answers, each a block space.Gap rows apart from the next. It returns them with the answer on each
// line, -1 for a gap line, and the row that ends the highlighted answer, which the sheet keeps visible.
func choices(labels []string, picked, w int, look theme.Theme) ([]string, []int, int) {
	var lines []string
	var picks []int
	end := 0
	for r, label := range labels {
		if r > 0 {
			for range space.Gap {
				lines, picks = append(lines, ""), append(picks, -1)
			}
		}
		for _, line := range choiceRows(r+1, len(labels), label, r == picked, w, look) {
			lines, picks = append(lines, line), append(picks, r)
		}
		if r == picked {
			end = len(lines) - 1
		}
	}
	return lines, picks, end
}

// unpicked returns n entries of -1, for the lines of a sheet without an answer.
func unpicked(n int) []int {
	picks := make([]int, n)
	for i := range picks {
		picks[i] = -1
	}
	return picks
}

// pickAt returns the answer on a row in a sheet's view, which starts at line start of the lines that picks describes. It reports false when
// the row has no answer.
func pickAt(picks []int, start, y int) (int, bool) {
	at := start + y
	if y < 0 || at < 0 || at >= len(picks) || picks[at] < 0 {
		return 0, false
	}
	return picks[at], true
}

// rowKey returns the number key that picks a sheet's answer on row n, counted from 1. It returns an empty key past row 9, because a number
// key picks only rows 1 to 9.
func rowKey(n int) string {
	if n < 1 || n > 9 {
		return ""
	}
	return strconv.Itoa(n)
}

// spareKeys returns the number keys that pick none of the answers on a sheet with answers numbered 1 to rows: the digits after the last
// answer, then 0, which never picks an answer.
func spareKeys(rows int) []string {
	var spare []string
	for n := rows + 1; n <= 9; n++ {
		spare = append(spare, strconv.Itoa(n))
	}
	return append(spare, "0")
}

// keyed returns a sheet's buttons with keys that never pick an answer, on a sheet with answers numbered 1 to rows. A button keeps the key
// that the sheet gave it and its action's own enter, esc, y or n, and each other button takes the next spare number (spareKeys) in the
// buttons' order. The window manager numbers a button without a key from 1, which could be an answer's number, so a button without a spare
// number is left out. A button for an action that has its own keys is left out first, because those keys still press the action, and a
// button for an action without keys is left out only when other such buttons took every spare number.
func keyed(km *keys.Map, rows int, hints []wm.Hint) []wm.Hint {
	spare := slices.DeleteFunc(spareKeys(rows), func(key string) bool {
		return slices.ContainsFunc(hints, func(hint wm.Hint) bool { return hint.Key == key })
	})
	// numbered reports whether the button takes a spare number: it presses an action, and neither the sheet nor that action gives it a key
	numbered := func(hint wm.Hint) bool { return hint.Action != "" && hint.Key == "" && km.Pressed(hint.Action) == "" }
	// room counts the spare numbers left for buttons for actions with keys, after each button for an action without keys took one
	room := len(spare)
	for _, hint := range hints {
		if numbered(hint) && len(km.Sendable(hint.Action)) == 0 {
			room--
		}
	}
	out := make([]wm.Hint, 0, len(hints))
	for _, hint := range hints {
		if numbered(hint) {
			if len(km.Sendable(hint.Action)) > 0 {
				if room <= 0 {
					continue
				}
				room--
			}
			if len(spare) == 0 {
				continue
			}
			hint.Key, spare = spare[0], spare[1:]
		}
		out = append(out, hint)
	}
	return out
}

// command returns the full command at space.Lead, each line wrapped to the sheet's text columns. A sheet too narrow for one column of text
// past space.Lead sets the command at the first column. The model wrote the command, so it goes through safe: a carriage return starts a
// line of its own rather than drawing over the start of the line and hiding it, and nothing in it restyles the sheet.
func (a *approval) command(w int) []string {
	lead, room := indent, w-space.Lead
	if room < 1 {
		lead, room = "", max(w, 1)
	}
	var out []string
	for _, line := range strings.Split(safe(a.request.GetCommand()), "\n") {
		for _, part := range strings.Split(render.Wrap(line, room), "\n") {
			out = append(out, lead+part)
		}
	}
	return out
}

// lines returns the prompt's lines at the width, drawn again only when the prompt, its state, the width, the look or the deadline's passing
// changed.
func (a *approval) lines(w int) []string {
	look := a.chat.kit.Env.Theme
	deadline := a.request.GetDeadline()
	now := sheetLines{version: a.version, width: w, look: look.ID(), late: deadline != nil && !deadline.AsTime().After(time.Now())}
	if a.drawn.holds(now) {
		a.cursor, a.picks = a.drawn.cursor, a.drawn.picks
		return a.drawn.lines
	}
	now.lines = a.draw(w)
	now.cursor, now.picks = a.cursor, a.picks
	a.drawn = now
	return now.lines
}

// draw returns the prompt's rows in a sheet w columns wide: the reason for the flag, then the command, then the answers, each block
// space.Gap rows apart from the next, every block's text from space.Lead to the sheet's last text column and the cursor in the mark column.
func (a *approval) draw(w int) []string {
	w = lineWidth(w)
	look := a.chat.kit.Env.Theme
	paint := func(tint func(string, theme.Theme) string) func(string) string {
		return func(text string) string { return tint(text, look) }
	}
	var lines []string
	if reason := safe(a.request.GetReason()); reason != "" {
		lines = append(lines, atLead("", reason, w, paint(render.Warm))...)
	}
	if a.request.GetSmartDenied() {
		lines = append(lines, atLead("", "The safety check refused this command. Allowing it overrides the check.", w, paint(render.Bad))...)
	}
	if deadline := a.request.GetDeadline(); deadline != nil && deadline.AsTime().After(time.Now()) {
		lines = append(lines, atLead("", "If you don't answer by "+deadline.AsTime().Local().Format("15:04")+", the command is denied.", w,
			paint(render.Dim))...)
	}
	if len(lines) > 0 {
		lines = append(lines, make([]string, space.Gap)...)
	}
	lines = append(append(lines, a.command(w)...), make([]string, space.Gap)...)
	labels := make([]string, 0, a.rows())
	for _, choice := range a.request.GetChoices() {
		labels = append(labels, safeLine(choice.GetLabel()))
	}
	labels = append(labels, "No, and tell the agent what to do instead ›")
	answered, picks, end := choices(labels, a.row, w, look)
	// The selected answer's last row stays visible, so the whole answer shows
	a.cursor, a.picks = len(lines)+end, append(unpicked(len(lines)), picks...)
	return append(lines, answered...)
}

func (a *approval) View(w, h int) string {
	lines := a.lines(w)
	return a.scroll.view(lines, a.picks, a.cursor, w, h, a.chat.kit.Env.Theme)
}

func (c *chat) SheetArea(w, _ int) wm.Box {
	return wm.Box{Y: c.above, W: max(w-c.flanked.gutter, 1), H: max(c.rows-c.flanked.band, 1)}
}

// Shows the oldest approval prompt waiting in place of the prompt, keeping its place while the same one waits, and takes it away once
// none does
func (c *chat) ask() tea.Cmd {
	if !c.log.busy {
		c.outcome = ""
	}
	pending := c.log.approvals
	if c.replying && !slices.ContainsFunc(pending, func(p *agentv1.Approval) bool { return p.GetId() == c.replyTo }) {
		c.replying, c.replyTo, c.composer.Hint = false, "", c.hint()
	}
	if c.replying {
		return nil
	}
	var request *agentv1.Approval
	// A window that may not write its session answers nothing for it: the terminal that runs the session asks there
	if len(pending) > 0 && !c.readOnly() {
		request = pending[0]
	}
	if c.sheet != nil && request != nil && c.sheet.request.GetId() == request.GetId() {
		if c.sheet.request != request {
			c.sheet.version++
		}
		c.sheet.request, c.sheet.waiting = request, len(pending)
		return nil
	}
	var cmds []tea.Cmd
	if c.sheet != nil {
		cmds = append(cmds, c.kit.WM.DismissCard(c.sheet))
		c.sheet = nil
	}
	if request == nil {
		return tea.Batch(cmds...)
	}
	c.sheet = newApproval(c, request, len(pending))
	return tea.Batch(append(cmds, c.kit.WM.Attach(c, c.sheet))...)
}

// Moves to the prompt to deny the command shown and tell the agent what to do instead. Sending the words denies, an empty prompt comes back
func (c *chat) reply() tea.Cmd {
	sheet := c.sheet
	if sheet == nil {
		return nil
	}
	c.sheet, c.replying, c.replyTo = nil, true, sheet.request.GetId()
	c.composer.Hint = "Tell the agent what to do instead · " + c.kit.WM.Keys().Display("session.stop") + " goes back to the question"
	return c.kit.WM.DismissCard(sheet)
}

// Answers the prompt: yes once, for the session or always, or no along with the reason the user gave
func (c *chat) decide(request string, scope agentv1.ApprovalScope, reason string) tea.Cmd {
	// A window that may not write its session never answers that session's approvals, whatever asked
	if c.readOnly() {
		return nil
	}
	id, on := c.id, c.on()
	sending := c.await("Sending your answer...")
	return tui.Async(func() func() tea.Cmd {
		var err error
		outcome := "denied"
		if scope == agentv1.ApprovalScope_APPROVAL_SCOPE_UNSPECIFIED {
			_, err = c.desk.agents.Deny(c.kit.Env.Ctx, &agentv1.DenyRequest{SessionId: id, Id: request, Reason: reason, Profile: on})
		} else {
			_, err = c.desk.agents.Approve(c.kit.Env.Ctx, &agentv1.ApproveRequest{SessionId: id, Id: request, Scope: scope, Profile: on})
			outcome = map[agentv1.ApprovalScope]string{agentv1.ApprovalScope_APPROVAL_SCOPE_ONCE: "allowed once",
				agentv1.ApprovalScope_APPROVAL_SCOPE_SESSION: "allowed for this session", agentv1.ApprovalScope_APPROVAL_SCOPE_ALWAYS: "always allowed"}[scope]
		}
		return func() tea.Cmd {
			sending()
			if err != nil {
				c.log.note(failed("Your answer was not sent.", err))
				return nil
			}
			c.outcome = outcome
			return nil
		}
	})
}

// Asks in the window before a command that deletes or resets something, unless confirmations are off, then runs it. A cancel shows its
// note in the window
func (c *chat) confirm(command, detail string, then func() tea.Cmd) tea.Cmd {
	if c.readOnly() {
		return nil
	}
	id, on := c.id, c.on()
	asking := c.await("Checking before /" + command + " runs...")
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.Confirm(c.kit.Env.Ctx, &agentv1.ConfirmRequest{SessionId: id, Command: command, Detail: detail, Profile: on})
		return func() tea.Cmd {
			asking()
			switch {
			case err != nil:
				c.say("/"+command, lang.Reason(err))
				return nil
			case !response.GetOk():
				c.say("/"+command, response.GetNote())
				return nil
			}
			if note := strings.TrimSpace(response.GetNote()); note != "" {
				c.say("/"+command, note)
			}
			return then()
		}
	})
}

// Turns asking before risky commands off for the session, or on again, as /yolo does
func (c *chat) yolo() tea.Cmd {
	if c.id == "" {
		c.log.note(approvalsconfig.NoSession)
		return nil
	}
	return c.send("/yolo")
}
