package agent

import (
	"github.com/lotekrelay/icebath/v2/internal/acp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// registerAcp exposes the agent over the Agent Client Protocol so editors can drive sessions and select models and reasoning effort.
func registerAcp(registry *acp.Registry, agent *server.Agent) {
	registry.Register(agent.Editors())
}
