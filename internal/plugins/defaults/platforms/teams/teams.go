package teams

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/teams/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/teams/gateway"
)

// Microsoft Teams: a bot of the profile's own in Teams, whose messages Teams posts to icebath and which answers through the Bot Framework
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
