package a2a

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/tools"
)

// Register registers the Agent2Agent (A2A) platform, config, tools, and security checks.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	agents := gateway.Register(registries.Gateway, registries.Tools)
	tools.Register(registries.Tools, agents)
	security.Register(registries.Security)
}
