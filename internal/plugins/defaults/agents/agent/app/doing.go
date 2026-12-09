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
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// doings records what last happened in the session that a window shows, which the window reactions read
type doings struct {
	// began is when the latest reply started, and stopped reports whether that reply was stopped. ended is when a reply last ended well,
	// failed is when a reply last failed, said is when the user last sent the session a message, and last is when anything last happened
	// in the session
	began, ended, failed, said, last time.Time
	stopped                          bool
	// finished reports whether the reply that ended last left every task in its task list done
	finished bool
	// message is the user's last message
	message string
	// draft is the composer text from the last check, and typed is when that text last changed. The user counts as typing for typingFor
	// after a change
	draft string
	typed time.Time
}

// typingFor is how long the user counts as typing after the composer text last changed
const typingFor = 2500 * time.Millisecond

// Doing reports what the session in the window does now, what last happened in it, and the screen cell where that activity shows
func (c *chat) Doing() tui.Activity {
	t := &c.log
	a := tui.Activity{Busy: t.busy, Waiting: len(t.approvals) > 0 || t.questions != nil, Tool: t.busy && len(t.waiting) > 0,
		Thinking: t.busy && t.reasoning.Len() > 0 && t.text.Len() == 0, Ended: c.did.ended, Finished: c.did.finished, Failed: c.did.failed,
		Said: c.did.said, Message: c.did.message, Last: c.did.last}
	a.Spot, a.Spotted = c.spot(a.Waiting)
	return a
}

// spot returns the screen cell that shows what the session is doing, from the last window drawing: the middle of the waiting approval or
// question, otherwise the composer cursor while the user types, otherwise the end of the newest visible line during a reply. It returns
// false when none of these applies or the window has not been drawn. It also notes each change to the composer text, so the user counts
// as typing for typingFor after a change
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

// noted records what an event from the session stream reports: a reply that begins, fails, is stopped or ends well, and the time of the
// latest event. busy is the transcript busy state before the event. Events that a stream replays when it opens happened earlier, so noted
// skips them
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
	case notice == agentlaunch.Stopped:
		c.did.stopped = true
	case busy && !c.log.busy && !c.did.stopped && !c.did.failed.After(c.did.began):
		c.did.ended, c.did.finished = now, c.tasksDone()
	}
}

// wrote records a message that the user sent the session from this window. It skips empty text and text that starts with a slash
func (c *chat) wrote(text string) {
	if text = strings.TrimSpace(text); text == "" || strings.HasPrefix(text, "/") {
		return
	}
	now := time.Now()
	c.did.said, c.did.message, c.did.last = now, text, now
}

// tasksDone reports whether the newest call to a task list tool in the last reply left every task done. A task list tool has a view that
// counts tasks. It returns false when no such call in the reply reports a count
func (c *chat) tasksDone() bool {
	t := &c.log
	for i := len(t.entries) - 1; i >= max(t.replyFrom, 0); i-- {
		e := t.entries[i]
		calls := e.message.GetToolCalls()
		for k := len(calls) - 1; k >= 0; k-- {
			call := tools.Shown(calls[k])
			view, ok := c.view(cmp.Or(c.tools[call.GetName()].GetView(), call.GetName()))
			if !ok || view.Tasks == nil || k >= len(e.answers) || e.answers[k] < 0 {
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
