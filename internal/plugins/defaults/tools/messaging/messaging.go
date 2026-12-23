package messaging

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/messaging/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/messaging/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/messaging/tools"
)

// Register registers the send_message tool, the messaging service and /send, all backed by the gateway host.
func Register(registries *plugins.Registries) {
	tools.Register(registries.Tools, registries.Gateway.Host())
	server.Register(registries.Server, registries.Config, registries.Gateway)
	slash.Register(registries.Slash, registries.Gateway)
}
