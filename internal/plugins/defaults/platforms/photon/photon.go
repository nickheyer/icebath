package photon

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/photon/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/photon/gateway"
)

// Photon: iMessage through Photon's Spectrum, which a small Node program beside icebath talks to, set up by the package host and run as
// the terminal host runs the programs of a profile
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Packages.Host(), registries.Terminal.Host())
}
