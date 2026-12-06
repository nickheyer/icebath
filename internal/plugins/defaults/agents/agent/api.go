package agent

import (
	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// The agent answers the prompts of the runs programs start over the HTTP API, takes their guidance, and holds a session to the model
// a program names for it
func registerApi(registry *api.Registry, agent *server.Agent) {
	registry.Register(agent.Answers())
}
