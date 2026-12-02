package messaging

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/messaging/tools"
)

// Messaging: a tool the agent sends messages with to the chats of the profile's chat apps, wherever its session runs
func Register(registries *plugins.Registries) {
	tools.Register(registries.Tools, registries.Gateway.Host())
}
