package app

import (
	"time"

	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// attention builds the event that Weigh judges for this window: a reply that ended, with Stopped set when the user stopped it, a reply that
// failed, or a wait on the user. It records how long the reply ran, the minimum reply length for the bell, and whether the user is typing
// in the window. The notification text has the masked session title (maskedTitle) and one line about the event without any message text.
// The session, folder and project fill the Warp payload
func (c *chat) attention(kind string, bell bool) tui.Attention {
	a := tui.Attention{Kind: kind, Bell: bell, Stopped: kind == tui.ReplyDone && c.did.stopped, Title: c.maskedTitle(),
		Session: c.id, Folder: c.folder, Project: safeLine(c.log.state.GetProject()), Took: time.Since(c.did.began), After: c.desk.works.bellAfter}
	// The user types in this window when the window is frontmost, the terminal has the focus, and the prompt changed within typingFor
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
