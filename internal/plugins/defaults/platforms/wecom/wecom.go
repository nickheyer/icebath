package wecom

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/wecom/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/wecom/gateway"
)

// Register registers the WeCom bot and callback app config and gateway platforms.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
