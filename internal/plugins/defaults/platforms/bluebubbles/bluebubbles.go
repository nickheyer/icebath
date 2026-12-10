package bluebubbles

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/bluebubbles/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/bluebubbles/gateway"
)

// Register registers the BlueBubbles (iMessage) platform and its configuration.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
