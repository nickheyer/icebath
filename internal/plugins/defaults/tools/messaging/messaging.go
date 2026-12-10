package messaging

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/messaging/tools"
)

// Register registers the send_message tool backed by the gateway host.
func Register(registries *plugins.Registries) {
	tools.Register(registries.Tools, registries.Gateway.Host())
}
