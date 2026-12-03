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

// What happened last in the session a window shows, which what reacts to the window reads
type doings struct {
	// When the reply under way began, whether it was stopped, and when a reply last ended well, when one failed, when the person last sent
	// the session a message and when anything last happened in it
	began, ended, failed, said, last time.Time
	stopped                          bool
	// The reply that ended last left every task of its list done
	finished bool
	// What the person's last message said
	message string
	// Text of the composer as last seen and when it last changed, the person typing for a while after
	draft string
	typed time.Time
}

// How long after the composer last changed the person counts as typing
const typingFor = 2500 * time.Millisecond

// What the session the window shows does now and what last happened in it, as its transcript has it, and where on the screen it shows
func (c *chat) Doing() tui.Activity {
	t := &c.log
	a := tui.Activity{Busy: t.busy, Waiting: len(t.approvals) > 0 || t.questions != nil, Tool: t.busy && len(t.waiting) > 0,
		Thinking: t.busy && t.reasoning.Len() > 0 && t.text.Len() == 0, Ended: c.did.ended, Finished: c.did.finished, Failed: c.did.failed,
		Said: c.did.said, Message: c.did.message, Last: c.did.last}
	a.Spot, a.Spotted = c.spot(a.Waiting)
	return a
}

// Cell of the screen where what the session does shows, as the window was last drawn: the middle of the approval or the question that
// waits, else the cursor of the composer while the person types, else the end of the newest line in view while a reply is under way;
// false for none, or for a window not drawn yet. Notes the composer's text as it reads it, so typing is known by its changes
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

// Notes what an event of the session's stream says happened: a reply beginning, failing, being stopped or ending well, and the moment
// anything happened; what a stream replays as it opens happened before and notes nothing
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

// Notes a message the person sent the session from this window; a slash word is no message
func (c *chat) wrote(text string) {
	if text = strings.TrimSpace(text); text == "" || strings.HasPrefix(text, "/") {
		return
	}
	now := time.Now()
	c.did.said, c.did.message, c.did.last = now, text, now
}

// Whether the newest call in the last reply of a tool that keeps a list of tasks left every task of it done; false when no call of such
// a tool in the reply tells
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
			done, total, told := view.Tasks(toolsapp.Call{Arguments: call.GetArguments(), Result: answer.GetText(), Failed: answer.GetFailed(),
				Ended: true, Display: answer.GetShown(), Settings: c.desk.shown})
			if told {
				return done == total
			}
		}
	}
	return false
}
