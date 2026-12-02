package buzz

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/buzz/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/buzz/gateway"
)

// Buzz: an account of the profile's in a Buzz community, reached through the buzz program, which runs in the environment the profile's
// commands get
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Terminal.Host())
}
