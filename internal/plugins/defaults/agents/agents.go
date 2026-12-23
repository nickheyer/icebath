package agents

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms"
)

func Register(registries *plugins.Registries) {
	agent.Register(registries)
	rooms.Register(registries)
	bots.Register(registries)
}
