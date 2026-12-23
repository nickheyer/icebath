package line

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/line/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/line/gateway"
)

// Registers LINE config and Messaging API gateway.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
