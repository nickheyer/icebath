package mattermost

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/mattermost/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/mattermost/gateway"
)

// Registers Mattermost config and bot gateway.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
