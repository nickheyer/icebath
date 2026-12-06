package agent

import (
	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// The agent answers the people who write in code editors: what they send goes into the session their editor follows, as a window's
// message does, and their editor picks the model that answers there and how hard it thinks
func registerAcp(registry *acp.Registry, agent *server.Agent) {
	registry.Register(agent.Editors())
}
