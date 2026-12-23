package weixin

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/weixin/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/weixin/gateway"
)

// Register registers the Weixin config and iLink gateway platform for personal WeChat accounts.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
