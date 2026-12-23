package transports

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/acp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/anthropicmessages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/bedrockconverse"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/chatcompletions"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexresponses"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/gemininative"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay"
)

func Register(registries *plugins.Registries) {
	anthropicmessages.Register(registries)
	chatcompletions.Register(registries)
	codexresponses.Register(registries)
	bedrockconverse.Register(registries)
	gemininative.Register(registries)
	acp.Register(registries)
	codexappserver.Register(registries)
	relay.Register(registries)
}
