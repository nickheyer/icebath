package buzz

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/buzz/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/buzz/gateway"
)

// Register registers the Buzz platform, configuration, and gateway.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Terminal.Host())
}
