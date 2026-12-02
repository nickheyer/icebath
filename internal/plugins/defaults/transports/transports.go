package transports

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/acp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/anthropicmessages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/bedrockconverse"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/chatcompletions"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexresponses"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/gemininative"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay"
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
