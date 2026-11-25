package yuanbao

import (
	"github.com/nickheyer/icebath/internal/plugins"
	"github.com/nickheyer/icebath/internal/plugins/defaults/platforms/yuanbao/config"
	"github.com/nickheyer/icebath/internal/plugins/defaults/platforms/yuanbao/gateway"
	"github.com/nickheyer/icebath/internal/plugins/defaults/platforms/yuanbao/tools"
)

// Yuanbao: a bot of the profile's own in Tencent Yuanbao, heard over a socket it keeps open, with tools for its groups and stickers
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	tools.Register(registries.Tools, registries.Gateway)
}
