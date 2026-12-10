package app

import (
	"time"

	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// attention constructs a notification event with title, body, timing, and typing state.
func (c *chat) attention(kind string, bell bool) tui.Attention {
	a := tui.Attention{Kind: kind, Bell: bell, Stopped: kind == tui.ReplyDone && c.did.stopped, Title: c.maskedTitle(),
		Session: c.id, Folder: c.folder, Project: safeLine(c.log.state.GetProject()), Took: time.Since(c.did.began), After: c.desk.works.bellAfter}
	// Treat the user as typing only when this window and terminal are focused and recent input occurred.
	a.Typing = c.kit.Focused() == wm.Card(c) && !c.kit.WM.Blurred() && time.Since(c.composer.TypedAt()) < typingFor
	switch {
	case kind == tui.WaitsOnYou && len(c.log.approvals) > 0:
		a.Body = "Waiting for your approval."
	case kind == tui.WaitsOnYou:
		a.Body = "The agent asked a question."
	case kind == tui.ReplyFailed:
		a.Body = "The reply failed."
	default:
		a.Body = "The reply is ready."
	}
	return a
}
