package gateway

import "errors"

// SessionsOnlyFeature is the capability a server serving sessions only names, so a window attached to it runs the schedules and chat
// apps the server leaves alone, and a client can tell it from a full server.
const SessionsOnlyFeature = "sessions_only"

// errSessionsOnly refuses connecting a chat app in a server that serves sessions only.
var errSessionsOnly = errors.New("This icebath server serves sessions only, so it connects no chat apps and runs no scheduled jobs. " +
	"Turn off Sessions only in /settings and restart the server to connect them.")

// sessionsOnlyNote is the note a chat app turned on shows in a server that serves sessions only.
const sessionsOnlyNote = "Not connected: this server serves sessions only. Turn off Sessions only in /settings and restart it to " +
	"connect chat apps."

// SessionsOnly records whether this server process serves sessions only: it claims no schedules, so it connects no chat apps and fires
// no scheduled jobs, while a job run asked for by someone still runs. Only the long-lived server process calls it.
func (g *Gateway) SessionsOnly(on bool) {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	g.lifecycle.sessionsOnly = on
}

// ServesSessionsOnly reports whether this server process serves sessions only.
func (g *Gateway) ServesSessionsOnly() bool {
	g.lifecycle.mu.Lock()
	defer g.lifecycle.mu.Unlock()
	return g.lifecycle.sessionsOnly
}

// sessionsOnlyStatus notes on status why a chat app turned on is not connected in a server that serves sessions only.
func (g *Gateway) sessionsOnlyStatus(status *Status) {
	if status.Wanted && status.State == "" && g.ServesSessionsOnly() {
		status.Note = sessionsOnlyNote
	}
}
