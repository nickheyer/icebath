package chatcompletions

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/chatcompletions/transport"
)

func Register(registries *plugins.Registries) {
	transport.Register(registries.Transport, registries.Config, registries.Provider, registries.Models.Host())
}
