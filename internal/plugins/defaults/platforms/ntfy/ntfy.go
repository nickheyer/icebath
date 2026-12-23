package ntfy

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/ntfy/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/ntfy/gateway"
)

// Registers ntfy config and topic streaming gateway.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
