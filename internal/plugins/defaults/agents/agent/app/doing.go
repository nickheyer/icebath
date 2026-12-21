package app

import (
	"cmp"
	"image"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// doings tracks recent session lifecycle timestamps and composer typing state.
type doings struct {
	// Timestamps for the latest reply lifecycle and user activity.
	began, ended, failed, said, last time.Time
	stopped                          bool
	// Whether all tasks in the latest reply were completed.
	finished bool
	// Most recent message sent by the user.
	message string
	// Last observed composer draft and edit timestamp.
	draft string
	typed time.Time
}

// typingFor is the duration after a draft edit during which the user is considered typing.
const typingFor = 2500 * time.Millisecond

// Doing returns the current activity state and screen focus point for the session.
func (c *chat) Doing() tui.Activity {
	t := &c.log
	a := tui.Activity{Busy: t.busy, Waiting: len(t.approvals) > 0 || t.questions != nil, Tool: t.busy && len(t.waiting) > 0,
		Thinking: t.busy && t.reasoning.Len() > 0 && t.text.Len() == 0, Ended: c.did.ended, Finished: c.did.finished, Failed: c.did.failed,
		Said: c.did.said, Message: c.did.message, Last: c.did.last}
	a.Spot, a.Spotted = c.spot(a.Waiting)
	return a
}

// spot returns the screen coordinate of the active UI element (sheet, cursor, or streaming line).
func (c *chat) spot(waiting bool) (image.Point, bool) {
	now := time.Now()
	if draft := c.composer.Value(); draft != c.did.draft {
		c.did.draft, c.did.typed = draft, now
	}
	origin := image.Pt(c.flanked.origin[0], c.flanked.origin[1])
	tall := c.rows - c.flanked.band
	switch {
	case c.rows == 0:
	case waiting && (c.sheet != nil || c.inquiry != nil):
		return origin.Add(image.Pt(max(c.barX, 2)/2, c.above+c.shown+max(tall-c.shown, 0)/2)), true
	case now.Sub(c.did.typed) < typingFor:
		if cursor := c.Cursor(); cursor != nil {
			return origin.Add(image.Pt(cursor.X, cursor.Y)), true
		}
		return origin.Add(image.Pt(0, c.prompt)), true
	case c.log.busy && len(c.lines) > c.top:
		last := min(c.top+c.shown, len(c.lines)) - 1
		return origin.Add(image.Pt(ansi.StringWidth(c.lines[last].text), c.above+last-c.top)), true
	}
	return image.Point{}, false
}

// noted updates lifecycle timestamps from live stream events, ignoring initial replay events.
func (c *chat) noted(response *agentv1.WatchResponse, replay, busy bool) {
	if replay {
		return
	}
	now := time.Now()
	c.did.last = now
	notice := response.GetNotice()
	switch {
	case !busy && c.log.busy:
		c.did.began, c.did.stopped = now, false
	case strings.HasPrefix(notice, agentlaunch.Failed):
		c.did.failed = now
	case response.GetStopped() != nil:
		c.did.stopped = true
	case busy && !c.log.busy && !c.did.stopped && !c.did.failed.After(c.did.began):
		c.did.ended, c.did.finished = now, c.tasksDone()
	}
}

// wrote records a non-command user message sent from this window.
func (c *chat) wrote(text string) {
	if text = strings.TrimSpace(text); text == "" || strings.HasPrefix(text, "/") {
		return
	}
	now := time.Now()
	c.did.said, c.did.message, c.did.last = now, text, now
}

// tasksDone reports whether the latest task-list tool call in the last reply completed all tasks.
func (c *chat) tasksDone() bool {
	t := &c.log
	for i := len(t.entries) - 1; i >= max(t.replyFrom, 0); i-- {
		e := t.entries[i]
		calls := e.message.GetToolCalls()
		for k := len(calls) - 1; k >= 0; k-- {
			call := tools.Shown(calls[k])
			label := primaryLabel(call)
			tool := c.tools[call.GetName()]
			view, ok := c.callView(label, tool, call.GetName())
			carriesTasks := label.GetCarriesTasks() || tool.GetDisplay().GetCarriesTasks() ||
				label.GetViewKind() == toolsv1.ToolViewKind_TOOL_VIEW_KIND_TASK_LIST ||
				tool.GetDisplay().GetViewKind() == toolsv1.ToolViewKind_TOOL_VIEW_KIND_TASK_LIST ||
				(ok && view.Tasks != nil)
			if !carriesTasks || k >= len(e.answers) || e.answers[k] < 0 {
				continue
			}
			if !ok || view.Tasks == nil {
				view, ok = c.view("todo")
			}
			if !ok || view.Tasks == nil {
				continue
			}
			answer := t.entries[e.answers[k]].message
			done, total, told := view.Tasks(toolsapp.Call{Arguments: cmp.Or(call.GetShown(), call.GetArguments()), Result: answer.GetText(),
				Failed: answer.GetFailed(), Ended: true, Display: answer.GetShown(), Settings: c.desk.shown})
			if told {
				return done == total
			}
		}
	}
	return false
}
