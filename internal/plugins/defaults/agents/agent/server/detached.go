package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A chat that names another session (/new, /resume, /branch, a handoff, a reset) leaves its earlier session usable from the apps:
// the gateway stops following it, so its replies reach its viewers only, never the chat, and Stop and controls act on it alone as
// on any session. Such a session is detached: no chat route names it any more. Its turns bind this computer's view instead of the
// chat, so what a turn there schedules or sends for "here" reaches the apps, never the chat that moved on; and a background result for
// it is treated as a local session's (notes.go). The chat naming it again (/resume) routes it to the chat once more.

// detachedSurface is the surface a detached session's turns name in place of its chat app.
const detachedSurface = "local"

// movedPast reports whether session is a chat session that no chat route names any more. A scheduled run's session and a session
// that never had a chat are not chat sessions; a session whose route cannot be read is taken as still routed.
func (a *Agent) movedPast(ctx context.Context, store sessions.Store, session *sessionsv1.Session) bool {
	surface := sessions.Surface(session)
	if tools.Local(surface) || tools.Scheduled(surface) || session.GetPeer().GetChatId() == "" {
		return false
	}
	route, err := store.Routing().RouteFor(ctx, session.GetId())
	return err == nil && route == nil
}
