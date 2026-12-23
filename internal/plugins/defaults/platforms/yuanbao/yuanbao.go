package yuanbao

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/yuanbao/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/yuanbao/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/yuanbao/tools"
)

// Register adds the Tencent Yuanbao WebSocket bot platform and its group/sticker tools.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	tools.Register(registries.Tools, registries.Gateway)
}
