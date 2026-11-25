package api

import (
	"github.com/nickheyer/icebath/internal/api"
	"github.com/nickheyer/icebath/internal/plugins/defaults/agents/agent/server"
)

// The agent answers the prompts of the runs programs start over the HTTP API, takes their guidance, and holds a session to the model
// a program names for it
func Register(registry *api.Registry, agent *server.Agent) {
	registry.Register(agent.Answers())
}
