package telegram

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/gateway"
)

// Telegram: a bot of the profile's own that people write to in direct chats, groups, forum topics and channels, and that answers in the
// chats of a business account whose owner connected it
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Speech.Host())
}
