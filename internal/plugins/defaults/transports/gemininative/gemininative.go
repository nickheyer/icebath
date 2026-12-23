package gemininative

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/gemininative/transport"
)

func Register(registries *plugins.Registries) {
	transport.Register(registries.Transport, registries.Config, registries.Provider, registries.Models.Host())
}
