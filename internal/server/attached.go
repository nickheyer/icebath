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

// SharesHost reports whether the window making the request in ctx shares the sessions of an embedded server that hosts its settings
// folder: either a window of another program that attached to that server through its control channel and a ticket it minted, or a
// window of the program that runs the server while other clients share its sessions. Unlike Attached, it does not require an already-open
// view stream on a specific session.
func SharesHost(ctx context.Context) bool {
	s, _ := ctx.Value(sharingKey{}).(*Server)
	window := WindowID(ctx)
	if s == nil || window == "" {
		return false
	}
	var hosted *Hosted
	if grant, ticketed := Granted(ctx); ticketed {
		hosted = grant.embedded
	} else if Own(ctx) {
		hosted = s.sharing.Load()
	}
	return hosted != nil && hosted.shares()
}

// Attached reports whether the window making the request in ctx shares the sessions of this embedded server for session, which lets it
// act on the session beside the window holding it without taking it over. Such a window belongs to another program that attached to this
// server through the settings folder's control channel and a ticket the server minted, or to the program that runs the server while other
// clients share its sessions, and it shows session right now: showing a session is what attaches a window to it, so attaching for one
// session grants nothing on another. It ends when the window stops showing the session, when every connection of the window closed and
// when this server stops hosting. The windows of a server that hosts its folder itself are never attached, and keep that server's own
// rules for which window drives a session.
func Attached(ctx context.Context, session string) bool {
	if !presenceID(session) || !SharesHost(ctx) {
		return false
	}
	s, _ := ctx.Value(sharingKey{}).(*Server)
	return s != nil && s.Windows.Shows(WindowID(ctx), session)
}

// shares reports whether the clients attached to this publication still share its sessions: it neither said it stops hosting nor
// closed. A publication an icebath server took the folder over from keeps sharing with the clients already attached to it.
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
