package agent

import (
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// The agent answers the people who write in the chat apps: what they send goes into the session their chat talks to, and what the agent
// writes, tells and asks there goes back to the chat
func registerGateway(registry *gateway.Registry, agent *server.Agent) {
	registry.Register(agent.Chats())
}
