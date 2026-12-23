package agent

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

type held struct {
	agent *server.Agent
}

// registerPause registers the agent's pause handler so active turns halt when paused and new turns are blocked.
func registerPause(registry *pause.Registry, agent *server.Agent) {
	registry.Register(held{agent: agent})
	agent.Pausing(registry.Host().Held)
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Agent replies", Waiting: -1,
		Resume: "New replies and subagents are blocked. Queued messages can be sent with /retry after unpausing."}}
}

// Halt cancels active agent replies for the paused profile.
func (h held) Halt(_ context.Context, stop pause.Stop) int {
	return h.agent.Halt(stop.Profile)
}
