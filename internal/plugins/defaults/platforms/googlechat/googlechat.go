package googlechat

import (
	"github.com/nickheyer/icebath/internal/plugins"
	"github.com/nickheyer/icebath/internal/plugins/defaults/platforms/googlechat/config"
	"github.com/nickheyer/icebath/internal/plugins/defaults/platforms/googlechat/gateway"
)

// Google Chat: a Chat app of the profile's own in Google Workspace, which reads what people write through a Pub/Sub subscription or
// an address Google posts to
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
