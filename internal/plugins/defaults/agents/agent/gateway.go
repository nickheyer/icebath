package agent

import (
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// registerGateway routes incoming chat platform messages to their corresponding agent sessions and returns replies and prompts.
func registerGateway(registry *gateway.Registry, agent *server.Agent) {
	registry.Register(agent.Chats())
}
