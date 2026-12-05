package app

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const approvalContext = "agent.approval"

var approvalKeys = []keys.Action{
	{ID: "agent.approve", Context: approvalContext, Label: "allow once", Doc: "Allow this command once", Default: []string{"y"}},
	{ID: "agent.deny", Context: approvalContext, Label: "deny", Doc: "Deny this command", Default: []string{"n"}},
	{ID: "agent.approve.session", Context: approvalContext, Label: "allow session", Doc: "Allow commands like this for the rest of the session", Default: []string{"s"}},
	{ID: "agent.approve.always", Context: approvalContext, Label: "always allow", Doc: "Allow commands like this from now on, without asking", Default: []string{"a"}},
	{ID: "agent.approval.page", Context: approvalContext, Label: "expand", Doc: "Page through a long command", Default: []string{"v", "V"}},
	{ID: "agent.approval.top", Context: approvalContext, Label: "top", Doc: "Jump to a long command's first page", Default: []string{"g", "home"}, Quiet: true},
	{ID: "agent.approval.down", Context: approvalContext, Label: "move down", Doc: "Move to the next answer", Default: []string{"j"}, Quiet: true},
	{ID: "agent.approval.up", Context: approvalContext, Label: "move up", Doc: "Move to the answer before", Default: []string{"k"}, Quiet: true},
	{ID: "agent.approval.scroll.down", Context: approvalContext, Label: "scroll down", Doc: "Scroll the session behind the question down a page", Default: []string{"pgdown"}, Quiet: true},
	{ID: "agent.approval.scroll.up", Context: approvalContext, Label: "scroll up", Doc: "Scroll the session behind the question up a page", Default: []string{"pgup"}, Quiet: true},
	{ID: "agent.yolo", Context: keys.Session, Label: "skip approvals", Doc: "Run commands without asking in this session, or ask again"},
}

// Rows of a long command shown at once, the page key bringing the rest
const commandPage = 10

// Approval prompt asked in the window in place of the prompt: what it was flagged as, the command a page at a time, the answers it takes
// picked with the arrows and enter or their number, and the row that goes to the prompt to deny and tell the agent what to do instead.
// Enter on an untouched prompt denies
type approval struct {
	chat    *chat
	request *agentv1.Approval
	// Prompts waiting, this one the oldest
	waiting int
	// Row under the cursor: a choice, or the last row to tell the agent what to do
	row  int
	page int
	// Line of the row under the cursor, kept in view
	cursor int
	// Count that moves with every change of the prompt or of where it stands, and its lines as last drawn with what they were drawn for
	version int
	drawn   sheetLines
}

// Lines of a sheet asked in the window as last drawn: the change of the sheet, the width and look they were drawn for and the key a long
// command pages with, whether a deadline they name had passed, and the line of the row under the cursor among them
type sheetLines struct {
	version, width int
	look           theme.ID
	key            string
	late           bool
	lines          []string
	cursor         int
}

// Whether the lines were drawn for all of what they show now
func (s sheetLines) holds(now sheetLines) bool {
	return s.lines != nil && s.version == now.version && s.width == now.width && s.look == now.look && s.key == now.key && s.late == now.late
}

// The rows in view of the lines from the row given, padded with blank rows to h, in rows of their own so the lines kept stay as drawn
func sheetView(lines []string, start, h int) string {
	out := make([]string, 0, h)
	out = append(out, lines[start:min(start+h, len(lines))]...)
	for len(out) < h {
		out = append(out, "")
	}
	return strings.Join(out, "\n")
}

func newApproval(c *chat, request *agentv1.Approval, waiting int) *approval {
	a := &approval{chat: c, request: request, waiting: waiting}
	a.row = max(slices.IndexFunc(request.GetChoices(), func(choice *agentv1.Choice) bool { return choice.GetValue() == "deny" }), 0)
	return a
}

func (a *approval) Title() string {
	title := "Allow the agent to run this?"
	if a.request.GetTitle() != "" {
		title = a.request.GetTitle()
	}
	if a.waiting > 1 {
		title += fmt.Sprintf(" · 1 of %d", a.waiting)
	}
	return title
}

func (a *approval) Key() string               { return a.chat.key + ":approval" }
func (a *approval) Init() tea.Cmd             { return nil }
func (a *approval) Contexts() []string        { return []string{approvalContext} }
func (a *approval) ClosesItself() bool        { return true }
func (a *approval) FitIn(w, h int) (int, int) { return w, min(len(a.lines(w)), h) }

// Where the prompt stands over everything, its window open nowhere: it came up by itself, so it holds its answer keys back a moment after it
// appears and while typing goes on, it stays through a click elsewhere until it is answered, and the wheel turned beside it scrolls the
// window under the pointer, as alpha's prompts do
func (a *approval) Guarded() bool     { return true }
func (a *approval) Sticky() bool      { return true }
func (a *approval) PassesWheel() bool { return true }

// Rows the cursor moves over: the choices, then telling the agent what to do
func (a *approval) rows() int {
	return len(a.request.GetChoices()) + 1
}

func (a *approval) offers(value string) bool {
	return slices.ContainsFunc(a.request.GetChoices(), func(choice *agentv1.Choice) bool { return choice.GetValue() == value })
}

// Answers the prompt takes by their value, the key of each and the word its button says
var answers = []struct{ value, action, verb string }{
	{"once", "agent.approve", "allow once"},
	{"session", "agent.approve.session", "allow session"},
	{"always", "agent.approve.always", "always allow"},
	{"deny", "agent.deny", "deny"},
}

// Buttons of the prompt: what enter does on the row under the cursor, then the key of every other answer it takes, then going to the prompt
// to tell the agent what to do instead, each once
func (a *approval) Hints() []wm.Hint {
	choices := a.request.GetChoices()
	picked := ""
	if a.row < len(choices) {
		picked = choices[a.row].GetValue()
	}
	enter := wm.Hint{Action: "palette.pick", Label: "tell agent"}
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
		if answer.value != picked && a.offers(answer.value) {
			hints = append(hints, wm.Hint{Action: answer.action})
		}
	}
	if picked != "" {
		hints = append(hints, wm.Hint{Action: "palette.close", Label: "tell agent"})
	}
	return hints
}

func (a *approval) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	switch msg := msg.(type) {
	case wm.ActionMsg:
		a.version++
		switch msg.ID {
		case "palette.up", "agent.approval.up":
			a.row = (a.row - 1 + a.rows()) % a.rows()
		case "palette.down", "agent.approval.down":
			a.row = (a.row + 1) % a.rows()
		case "agent.approval.top":
			a.page = 0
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
			a.page++
		case "palette.close":
			return a, a.chat.reply()
		}
	case tea.KeyPressMsg:
		if n, err := strconv.Atoi(msg.String()); err == nil && n >= 1 && n <= a.rows() {
			a.row, a.version = n-1, a.version+1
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

// choiceRows lays out one numbered answer of a sheet: the cursor in the mark column while the answer is under it, the number at space.Lead
// set right in the room of the widest number, and the label after it, wrapped under itself. The answer under the cursor is painted warm.
func choiceRows(number, count int, label string, picked bool, w int, look theme.Theme) []string {
	mark, paint := "", func(text string) string { return text }
	if picked {
		mark, paint = look.Glyphs.Forward, func(text string) string { return render.Warm(text, look) }
	}
	digits := strconv.Itoa(number)
	head := markCell(mark) + paint(strings.Repeat(" ", len(strconv.Itoa(count))-len(digits))+digits) + "  "
	return hanging(head, label, w, paint)
}

// Page of the command in view, at space.Lead, with the line counting its rows when it runs past one page
func (a *approval) command(w int) []string {
	look := a.chat.kit.Env.Theme
	var lines []string
	for _, line := range strings.Split(a.request.GetCommand(), "\n") {
		lines = append(lines, strings.Split(ansi.Hardwrap(line, max(w-space.Lead, 1), true), "\n")...)
	}
	size := commandPage
	if len(lines) <= size+1 {
		size = len(lines)
	}
	pages := (len(lines) + size - 1) / size
	start := a.page % pages * size
	end := min(start+size, len(lines))
	var out []string
	for _, line := range lines[start:end] {
		out = append(out, indent+line)
	}
	if pages > 1 {
		key := a.chat.kit.Env.Keys.Display("agent.approval.page")
		text := fmt.Sprintf("Lines %d to %d of %d. %s shows the next lines.", start+1, end, len(lines), key)
		if end == len(lines) {
			text = fmt.Sprintf("Lines %d to %d of %d. %s goes back to the first lines.", start+1, end, len(lines), key)
		}
		out = append(out, atLead("", text, w, func(part string) string { return render.Warm(part, look) })...)
	}
	return out
}

// Lines of the prompt at the width, drawn again only once the prompt, where it stands, the width, the look, the key a long command pages
// with or whether its deadline passed changed
func (a *approval) lines(w int) []string {
	look := a.chat.kit.Env.Theme
	deadline := a.request.GetDeadline()
	now := sheetLines{version: a.version, width: w, look: look.ID(), key: a.chat.kit.Env.Keys.Display("agent.approval.page"),
		late: deadline != nil && !deadline.AsTime().After(time.Now())}
	if a.drawn.holds(now) {
		a.cursor = a.drawn.cursor
		return a.drawn.lines
	}
	now.lines = a.draw(w)
	now.cursor = a.cursor
	a.drawn = now
	return now.lines
}

// Rows of the prompt at the width: what the command was flagged as, then the command, then the answers, each block a row apart from the
// next, every block's text at space.Lead and the cursor in the mark column
func (a *approval) draw(w int) []string {
	look := a.chat.kit.Env.Theme
	paint := func(tint func(string, theme.Theme) string) func(string) string {
		return func(text string) string { return tint(text, look) }
	}
	var lines []string
	if reason := a.request.GetReason(); reason != "" {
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
		labels = append(labels, choice.GetLabel())
	}
	labels = append(labels, "No, and tell the agent what to do instead ›")
	for r, label := range labels {
		lines = append(lines, choiceRows(r+1, len(labels), label, r == a.row, w, look)...)
		// The selected answer's last row stays visible, so the whole answer shows
		if r == a.row {
			a.cursor = len(lines) - 1
		}
	}
	return lines
}

func (a *approval) View(w, h int) string {
	lines := a.lines(w)
	return sheetView(lines, min(max(a.cursor-h+1, 0), len(lines)), h)
}

func (c *chat) SheetArea(w, _ int) wm.Box {
	return wm.Box{Y: c.above, W: max(w-c.flanked.gutter, 1), H: max(c.rows-c.flanked.band, 1)}
}

// Shows the oldest approval prompt waiting in place of the prompt, keeping its place while the same one waits, and takes it away once none does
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

// Answers the prompt: yes once, for the session or always, or no with what the user said
func (c *chat) decide(request string, scope agentv1.ApprovalScope, reason string) tea.Cmd {
	// A window that may not write its session answers no approval of it, whatever asked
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

// Asks in the window before a command that deletes or resets something, unless confirmations are off, then runs it. A cancel says so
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
				c.say("/"+command, tui.Reason(err))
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
