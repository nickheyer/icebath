package line

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/line/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/line/gateway"
)

// LINE: an official account of the profile's on LINE, whose messages LINE posts to icebath and which answers through the Messaging API
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
