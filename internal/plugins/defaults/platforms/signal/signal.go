package signal

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/signal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/signal/gateway"
)

// Register registers Signal configuration and gateway support.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Speech.Host())
}
