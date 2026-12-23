package telegram

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/gateway"
)

// Register registers the Telegram config, gateway platform, and uninstall handler.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, &gateway.Hosts{Speech: registries.Speech.Host(), Providers: registries.Provider,
		Credentials: registries.Credentials, Models: registries.Models, Sessions: registries.Sessions, Slash: registries.Slash,
		Terminal: registries.Terminal.Host(), Packages: registries.Packages.Host()})
	registerUninstall(registries.Uninstall)
}
