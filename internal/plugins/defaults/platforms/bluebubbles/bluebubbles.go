package bluebubbles

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/bluebubbles/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/bluebubbles/gateway"
)

// BlueBubbles: iMessage through a BlueBubbles server on a Mac of the person's own, which posts what people write and sends the answers
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
