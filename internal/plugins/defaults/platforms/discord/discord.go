package discord

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/tools"
)

// Register registers the Discord platform, configuration, and server management tools.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Speech.Host(), registries.Skills, registries.Slash, registries.Tools)
	tools.Register(registries.Tools, registries.Gateway)
}
