package agent

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// registerRunner registers the agent as the runner for non-interactive jobs and /bg background tasks.
func registerRunner(registry *runner.Registry, agent *server.Agent) {
	registry.Register(agent.Drives(registry.Host()))
}
