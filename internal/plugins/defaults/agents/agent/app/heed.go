package app

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// What happened in the window as the one rule of the kit weighs it: the reply that ended, stopped by the person or not, or failed, or the wait
// on the person; how long the reply ran and how long the bell asks, whether the person types in the window; the session's title with what
// looks like a secret masked as the logs mask it, one line of what happened and nothing of what was said, and the session, folder and
// project Warp's payload names
func (c *chat) attention(kind string, bell bool) tui.Attention {
	a := tui.Attention{Kind: kind, Bell: bell, Stopped: kind == tui.ReplyDone && c.did.stopped, Title: redact.Text(c.Title(), false, redact.Ends),
		Session: c.id, Folder: c.folder, Project: c.log.state.GetProject(), Took: time.Since(c.did.began), After: c.desk.works.bellAfter}
	// The person types in this window: it is in front, the terminal has the focus, and its prompt changed a moment ago
	a.Typing = c.kit.Focused() == wm.Card(c) && !c.kit.WM.Blurred() && time.Since(c.composer.TypedAt()) < typingFor
	switch {
	case kind == tui.WaitsOnYou && len(c.log.approvals) > 0:
		a.Body = "The agent waits for your approval."
	case kind == tui.WaitsOnYou:
		a.Body = "The agent has a question for you."
	case kind == tui.ReplyFailed:
		a.Body = "The reply failed."
	default:
		a.Body = "The reply is ready."
	}
	return a
}
