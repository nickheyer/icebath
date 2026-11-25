package runner

import (
	"github.com/nickheyer/icebath/internal/plugins/defaults/automation/loops/server"
	"github.com/nickheyer/icebath/internal/runner"
)

// The loops start the wakeups of the sessions' loops and heartbeats, looked for every little while as the server runs
func Register(registry *runner.Registry, loops *server.Loops) {
	registry.Register(loops)
}
