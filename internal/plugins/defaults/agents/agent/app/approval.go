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
	{ID: "agent.approval.up", Context: approvalContext, Label: "move up", Doc: "Move to the previous answer", Default: []string{"k"}, Quiet: true},
	{ID: "agent.approval.scroll.down", Context: approvalContext, Label: "scroll down", Doc: "Scroll the session behind the question down a page", Default: []string{"pgdown"}, Quiet: true},
	{ID: "agent.approval.scroll.up", Context: approvalContext, Label: "scroll up", Doc: "Scroll the session behind the question up a page", Default: []string{"pgup"}, Quiet: true},
	{ID: "agent.yolo", Context: keys.Session, Label: "skip approvals", Doc: "Run commands without asking in this session, or ask again"},
}

// Approval prompt state for a pending command.
type approval struct {
	chat    *chat
	request *agentv1.Approval

	waiting int // Number of queued approval prompts.
	// Selected row index: a choice, or the last row to reply with instructions.
	row int
	// Line index of the selected row.
	cursor int
	// Change counter and cached rendered lines.
	version int
	drawn   sheetLines
	// Choice index per rendered line, or -1 for non-choice lines.
	picks  []int
	scroll sheetScroll
}

// sheetLines caches rendered lines and layout state for an approval or question sheet.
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

// Reports whether cached lines match now.
func (s sheetLines) holds(now sheetLines) bool {
	return s.lines != nil && s.version == now.version && s.width == now.width && s.look == now.look && s.late == now.late
}

// sheetScroll manages vertical scrolling and scrollbar rendering for a sheet.
type sheetScroll struct {
	scroll toolsapp.Scroller
	// Last cursor line kept visible. Updated only when the cursor moves.
	kept  int
	turns *wheel.Wheel
}

// view renders visible sheet rows and scrolls to keep the selected answer visible.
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

// act handles paging actions and reports whether the action was consumed.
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

// top returns the first visible line index.
func (s *sheetScroll) top() int { return s.scroll.Top() }

// page scrolls down one page, wrapping back to the top at the end.
func (s *sheetScroll) page() {
	if !s.scroll.Scroll(s.scroll.Page()) {
		s.scroll.ScrollTo(0)
	}
}

// mouse handles wheel, click, and drag events on the sheet scrollbar.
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

// hover updates scrollbar hover state and reports whether it changed.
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

// Grabs reports whether (x, y) is on the scrollbar thumb.
func (a *approval) Grabs(x, y int) bool { return a.scroll.scroll.Grabs(x, y) }

// Hover updates scrollbar hover state and reports whether it changed.
func (a *approval) Hover(x, y int) bool { return a.scroll.hover(x, y) }

func (a *approval) Key() string               { return a.chat.key + ":approval" }
func (a *approval) Init() tea.Cmd             { return nil }
func (a *approval) Contexts() []string        { return []string{approvalContext} }
func (a *approval) ClosesItself() bool        { return true }
func (a *approval) FitIn(w, h int) (int, int) { return w, min(len(a.lines(w)), h) }

// Guard accidental key presses on appearance, stay sticky across outside clicks, and pass wheel events through.
func (a *approval) Guarded() bool     { return true }
func (a *approval) Sticky() bool      { return true }
func (a *approval) PassesWheel() bool { return true }

// rows returns the total number of selectable rows (choices plus custom reply).
func (a *approval) rows() int {
	return len(a.request.GetChoices()) + 1
}

func (a *approval) offers(value string) bool {
	return slices.ContainsFunc(a.request.GetChoices(), func(choice *agentv1.Choice) bool { return choice.GetValue() == value })
}

// answers maps choice values to their action IDs and button labels.
var answers = []struct{ value, action, verb string }{
	{"once", "agent.approve", "allow once"},
	{"session", "agent.approve.session", "allow session"},
	{"always", "agent.approve.always", "always allow"},
	{"deny", "agent.deny", "deny"},
}

// Hints returns the action hints for the approval prompt.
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
		// Left-clicking a choice selects it.
		if row, ok := pickAt(a.picks, a.scroll.top(), msg.Y); ok && msg.Button == tea.MouseLeft {
			a.row, a.version = row, a.version+1
			return a, a.pick()
		}
	}
	return a, nil
}

// pick submits the selected choice or opens the composer for custom instructions.
func (a *approval) pick() tea.Cmd {
	choices := a.request.GetChoices()
	if a.row >= len(choices) {
		return a.chat.reply()
	}
	return a.choose(choices[a.row].GetValue())
}

// choose submits the selected approval scope.
func (a *approval) choose(value string) tea.Cmd {
	if !a.offers(value) {
		return nil
	}
	scope := map[string]agentv1.ApprovalScope{"once": agentv1.ApprovalScope_APPROVAL_SCOPE_ONCE, "session": agentv1.ApprovalScope_APPROVAL_SCOPE_SESSION,
		"always": agentv1.ApprovalScope_APPROVAL_SCOPE_ALWAYS}[value]
	return a.chat.decide(a.request.GetId(), scope, "")
}

// choiceRows formats a single numbered choice wrapped at width w.
func choiceRows(number, count int, label string, picked bool, w int, look theme.Theme) []string {
	mark, paint := "", func(text string) string { return text }
	if picked {
		mark, paint = look.Glyphs.Forward, func(text string) string { return render.Warm(text, look) }
	}
	digits := strconv.Itoa(number)
	head := markCell(mark) + paint(strings.Repeat(" ", len(strconv.Itoa(count))-len(digits))+digits) + strings.Repeat(" ", render.ColumnGap)
	return hanging(head, label, w, paint)
}

// choices lays out numbered options with gaps and returns the lines, line-to-choice map, and cursor end line.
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

// unpicked returns n entries of -1 for lines without a selectable choice.
func unpicked(n int) []int {
	picks := make([]int, n)
	for i := range picks {
		picks[i] = -1
	}
	return picks
}

// pickAt returns the choice index at screen row y, or false if none.
func pickAt(picks []int, start, y int) (int, bool) {
	at := start + y
	if y < 0 || at < 0 || at >= len(picks) || picks[at] < 0 {
		return 0, false
	}
	return picks[at], true
}

// rowKey returns the digit shortcut ("1"-"9") for 1-based row n, or "" beyond 9.
func rowKey(n int) string {
	if n < 1 || n > 9 {
		return ""
	}
	return strconv.Itoa(n)
}

// spareKeys returns unused digit shortcuts ("1"-"9", then "0") after rows choices.
func spareKeys(rows int) []string {
	var spare []string
	for n := rows + 1; n <= 9; n++ {
		spare = append(spare, strconv.Itoa(n))
	}
	return append(spare, "0")
}

// keyed assigns unused digit keys to hints without colliding with numbered choices.
func keyed(km *keys.Map, rows int, hints []wm.Hint) []wm.Hint {
	spare := slices.DeleteFunc(spareKeys(rows), func(key string) bool {
		return slices.ContainsFunc(hints, func(hint wm.Hint) bool { return hint.Key == key })
	})
	// numbered reports whether a hint needs a spare digit key.
	numbered := func(hint wm.Hint) bool { return hint.Action != "" && hint.Key == "" && km.Pressed(hint.Action) == "" }
	// Reserve spare keys for actions without existing key bindings.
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

// command formats and wraps the sanitized approval command.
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

// lines returns cached rendered lines, recomputing when inputs change.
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

// draw renders the approval reason, command, and choices.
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
	// Keep the selected choice's last row visible so the full option is shown.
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

// ask attaches or updates the oldest pending approval sheet for a writable session.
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
	// Read-only windows do not prompt for approvals.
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

// reply dismisses the approval sheet and focuses the composer to send denial instructions.
func (c *chat) reply() tea.Cmd {
	sheet := c.sheet
	if sheet == nil {
		return nil
	}
	c.sheet, c.replying, c.replyTo = nil, true, sheet.request.GetId()
	c.composer.Hint = "Tell the agent what to do instead · " + c.kit.WM.Keys().Display("session.stop") + " goes back to the question"
	return c.kit.WM.DismissCard(sheet)
}

// decide submits an approval decision or denial reason to the server.
func (c *chat) decide(request string, scope agentv1.ApprovalScope, reason string) tea.Cmd {
	// Read-only windows never submit approval responses.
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
				c.log.note(failed("Could not send your answer.", err))
				return nil
			}
			c.outcome = outcome
			return nil
		}
	})
}

// confirm runs a server confirmation check before destructive commands.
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

// yolo toggles auto-approve for risky commands in this session.
func (c *chat) yolo() tea.Cmd {
	if c.id == "" {
		c.log.note(approvalsconfig.NoSession)
		return nil
	}
	return c.send("/yolo")
}
