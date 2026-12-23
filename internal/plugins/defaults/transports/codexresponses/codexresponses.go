package codexresponses

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexresponses/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexresponses/transport"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	transport.Register(registries.Transport, registries.Config, registries.Provider, registries.Models.Host())
}
