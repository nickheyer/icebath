package loops

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// registerSessions shows each session's loop and heartbeat in its control snapshot, where clients can pause, resume, and stop them.
func registerSessions(registry *sessions.Registry, loops *server.Loops) {
	registry.Register(server.Automating(loops))
}
