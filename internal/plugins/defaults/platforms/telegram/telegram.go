package telegram

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/gateway"
)

// Register registers the Telegram config, gateway platform, and uninstall handler.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Speech.Host())
	registerUninstall(registries.Uninstall)
}
