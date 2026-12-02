package a2a

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/tools"
)

// A2A: the profile's agent served to other agents over the Agent2Agent protocol, its skills read from the tools every profile has, and
// tools for it to ask other agents in turn, which count beside what its agent took
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	agents := gateway.Register(registries.Gateway, registries.Tools)
	tools.Register(registries.Tools, agents)
	security.Register(registries.Security)
}
