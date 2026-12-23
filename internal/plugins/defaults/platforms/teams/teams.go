package teams

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/teams/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/teams/gateway"
)

// Register registers the Microsoft Teams config and Bot Framework gateway platform.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
