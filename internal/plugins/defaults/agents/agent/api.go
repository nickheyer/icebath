package agent

import (
	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// registerApi registers the agent handler for HTTP API runs, supporting caller guidance and model selection.
func registerApi(registry *api.Registry, agent *server.Agent) {
	registry.Register(agent.Answers())
}
