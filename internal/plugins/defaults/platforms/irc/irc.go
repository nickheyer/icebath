package irc

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/irc/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/irc/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/irc/security"
)

// Registers IRC config, gateway connection, and security checks.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	security.Register(registries.Security)
}
