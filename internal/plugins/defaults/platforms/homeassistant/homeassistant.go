package homeassistant

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/homeassistant/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/homeassistant/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/homeassistant/tools"
)

// Registers Home Assistant config, gateway notifications, and entity control tools.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	tools.Register(registries.Tools)
}
