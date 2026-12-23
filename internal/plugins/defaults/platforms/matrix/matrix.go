package matrix

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/tools"
)

// Registers Matrix config, the homeserver sync gateway, and the room management tools.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, &gateway.Hosts{Providers: registries.Provider, Credentials: registries.Credentials,
		Models: registries.Models, Sessions: registries.Sessions, Slash: registries.Slash})
	tools.Register(registries.Tools, registries.Gateway)
}
