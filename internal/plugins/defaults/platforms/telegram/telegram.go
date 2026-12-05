package telegram

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/uninstall"
)

// Register adds Telegram: the profile's own bot that people write to in direct chats, groups, forum topics and channels, and that answers
// in a business account's chats after the account owner connects it. The bot's webhook is deleted with the profile's data.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Speech.Host())
	uninstall.Register(registries.Uninstall)
}
