package slack

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/slack/gateway"
)

// Slack: an app of the profile's own that people write to directly, in channels and in their threads, over Socket Mode
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
