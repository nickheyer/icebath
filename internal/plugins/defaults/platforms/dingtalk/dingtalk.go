package dingtalk

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/dingtalk/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/dingtalk/gateway"
)

// DingTalk: a robot of the profile's own in DingTalk, which hears over a socket it keeps open and answers through the open platform
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
