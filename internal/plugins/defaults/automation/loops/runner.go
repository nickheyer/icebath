package loops

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The loops start the wakeups of the sessions' loops and heartbeats, looked for every little while as the server runs
func registerRunner(registry *runner.Registry, loops *server.Loops) {
	registry.Register(loops)
}
