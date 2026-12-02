package homeassistant

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/homeassistant/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/homeassistant/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/homeassistant/tools"
)

// Home Assistant: the changes of the things in the person's home that the profile watches arrive as messages, answers go back as
// notifications, and the agent has tools to look at the home and act on it
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	tools.Register(registries.Tools)
}
