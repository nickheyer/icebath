package weixin

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/weixin/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/weixin/gateway"
)

// Weixin: a person's own WeChat account, linked through Tencent's iLink service by a code scanned with the phone
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
