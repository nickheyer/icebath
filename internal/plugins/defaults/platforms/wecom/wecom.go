package wecom

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/wecom/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/wecom/gateway"
)

// WeCom: a bot of the profile's own in WeCom that hears over a socket it keeps open, made by a scanned code where none is set, and the
// apps of the profile's organisations that WeCom posts messages to
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
