package agent

import (
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// registerGateway routes incoming chat platform messages to their corresponding agent sessions and returns replies and prompts.
func registerGateway(registry *gateway.Registry, agent *server.Agent) {
	registry.Register(agent.Chats())
}
