package buzz

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/buzz/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/buzz/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/buzz/terminal"
)

// Register registers the Buzz platform, configuration, gateway, and the credentials Buzz sessions' commands receive.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Terminal.Host())
	terminal.Register(registries.Terminal)
}
