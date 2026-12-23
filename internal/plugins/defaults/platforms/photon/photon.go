package photon

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/photon/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/photon/gateway"
)

// Register registers Photon config and iMessage gateway integration.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Packages.Host(), registries.Terminal.Host())
}
