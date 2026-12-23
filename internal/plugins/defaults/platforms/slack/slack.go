package slack

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/slash"
)

// Register registers the Slack Socket Mode plugin for direct messages, channels, and threads.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Tools)
	slash.Register(registries.Slash, registries.Gateway)
	server.Register(registries.Server, registries.Config, registries.Gateway)
}
