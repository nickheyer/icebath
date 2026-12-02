package mattermost

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/mattermost/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/mattermost/gateway"
)

// Mattermost: a bot account on a server of the person's choice, which people write to directly, in channels and in their threads
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
