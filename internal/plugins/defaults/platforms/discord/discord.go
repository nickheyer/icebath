package discord

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/tools"
)

// Discord: a bot of the profile's own that people write to directly, in the channels of servers and in their threads, with tools for
// the agent to read a server and look after it once the profile turns them on
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Speech.Host())
	tools.Register(registries.Tools, registries.Gateway)
}
