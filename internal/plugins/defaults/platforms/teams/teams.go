package teams

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/teams/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/teams/gateway"
)

// Register registers the Microsoft Teams config and Bot Framework gateway platform.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
