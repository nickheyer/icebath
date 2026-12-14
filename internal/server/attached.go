package server

import (
	"context"

	"connectrpc.com/connect/v2"
)

// sharingKey carries the server a request reached, so Attached can read its windows and publication.
type sharingKey struct{}

// shared puts the server into the context of every request it serves.
func (s *Server) shared(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		return next(context.WithValue(ctx, sharingKey{}, s), spec, stream)
	}
}

// SharesHost reports whether the window making the request in ctx belongs to a session-sharing window host: either a terminal that
// attached to this window through its control channel and a ticket it minted, or this window's own terminal while terminals share its
// sessions. Unlike Attached, it does not require an already-open view stream on a specific session.
func SharesHost(ctx context.Context) bool {
	s, _ := ctx.Value(sharingKey{}).(*Server)
	window := WindowID(ctx)
	if s == nil || window == "" {
		return false
	}
	var hosted *Hosted
	if grant, ticketed := Granted(ctx); ticketed {
		hosted = grant.window
	} else if Own(ctx) {
		hosted = s.sharing.Load()
	}
	return hosted != nil && hosted.shares()
}

// Attached reports whether the window making the request in ctx shares the sessions of this window host for session, which lets it act
// on the session beside the window holding it without taking it over. Such a window is a terminal that attached to this window through
// the settings folder's control channel and a ticket the window minted, or this window's own terminal while terminals share its
// sessions, and it shows session right now: showing a session is what attaches a window to it, so attaching for one session grants
// nothing on another. It ends when the window stops showing the session, when every connection of the window closed and when this
// window stops hosting. A server's terminals are never attached, and keep the server's own rules for which window drives a session.
func Attached(ctx context.Context, session string) bool {
	if !presenceID(session) || !SharesHost(ctx) {
		return false
	}
	s, _ := ctx.Value(sharingKey{}).(*Server)
	return s != nil && s.Windows.Shows(WindowID(ctx), session)
}

// Viewing records that the window making the request in ctx shows session of profile until the returned function runs.
func Viewing(ctx context.Context, profile, session string) func() {
	s, _ := ctx.Value(sharingKey{}).(*Server)
	window := WindowID(ctx)
	if s == nil || s.Windows == nil || window == "" || !presenceID(session) || !Reaches(ctx, profile) {
		return func() {}
	}
	return s.Windows.Viewing(window, profile, session)
}

// MoveViews carries every active window view on from in profile to to when a live session compacts onto a continuation ID.
func MoveViews(ctx context.Context, profile, from, to string) {
	s, _ := ctx.Value(sharingKey{}).(*Server)
	if s == nil || s.Windows == nil {
		return
	}
	s.Windows.MoveViews(profile, from, to)
}

// shares reports whether the terminals attached to this window still share its sessions: it neither said it stops hosting nor closed.
// A window a server took the folder over from keeps sharing with the terminals already attached to it.
func (h *Hosted) shares() bool {
	select {
	case <-h.closed:
		return false
	default:
		return !h.left.Load()
	}
}

// Shows reports whether window shows a session with id in any profile right now.
func (w *Windows) Shows(window, id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.clients[window]
	return c != nil && c.showing(id, "")
}
