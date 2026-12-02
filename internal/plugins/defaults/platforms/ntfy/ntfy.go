package ntfy

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/ntfy/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/ntfy/gateway"
)

// ntfy: a topic of an ntfy server that people publish to and the agent answers on, as push notifications on their phones
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
