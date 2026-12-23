package acp

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/acp/transport"
)

func Register(registries *plugins.Registries) {
	transport.Register(registries.Transport, registries.Credentials, registries.Models, registries.Config, registries.Provider,
		registries.Sessions, registries.Tools, registries.Server, registries.Approvals.Host(), registries.Terminal.Host(), registries.Skills)
}
