package connector

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/slash"
)

// Register adds the relay connector chat app: its settings, the link that carries every chat app the connector fronts, and the
// account link verbs as ConnectorService and /connector.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	apps := gateway.Register(registries.Gateway)
	slash.Register(registries.Slash, server.Register(registries.Server, registries.Config, apps), registries.Sessions)
}
