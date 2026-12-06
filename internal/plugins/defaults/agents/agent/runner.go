package agent

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The agent drives the sessions of runs nobody types into, such as scheduled jobs, and starts the background tasks of /bg through the host
func registerRunner(registry *runner.Registry, agent *server.Agent) {
	registry.Register(agent.Drives(registry.Host()))
}
