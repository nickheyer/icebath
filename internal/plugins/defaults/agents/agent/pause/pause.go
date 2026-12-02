package pause

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

type held struct {
	agent *server.Agent
}

// Registers what the replies of the agent hold while icebath is paused, and hands the agent the stop: no turn starts while it holds, and
// the replies going on stop as /stop stops one as it comes into force
func Register(registry *pause.Registry, agent *server.Agent) {
	registry.Register(held{agent: agent})
	agent.Pausing(registry.Host().Held)
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Replies of the agent", Waiting: -1,
		Resume: "No reply starts, and no subagent: a message to the agent is kept, and /retry sends it once the stop is lifted."}}
}

// Stops the replies going on of the scope of the stop
func (h held) Halt(_ context.Context, stop pause.Stop) int {
	return h.agent.Halt(stop.Profile)
}
