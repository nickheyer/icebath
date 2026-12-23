package dingtalk

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/dingtalk/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/dingtalk/gateway"
)

// Register registers the DingTalk platform and its configuration.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
