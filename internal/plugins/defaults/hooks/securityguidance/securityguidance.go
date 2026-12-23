package securityguidance

import (
	internalconfig "github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/status"
)

// Register wires security guidance hooks, configuration, RPC handlers, and diagnostics.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config, func() []internalconfig.Option {
		options := make([]internalconfig.Option, len(guidance.Rules))
		for i, rule := range guidance.Rules {
			options[i] = internalconfig.Option{Value: rule.Name, Title: rule.Title, About: rule.About}
		}
		return options
	})
	g := guidance.New()
	hooks.Register(registries.Hooks, g, registries.Tools)
	registerProfile(registries.Profile, g)
	verbs := server.Register(registries.Server, registries.Config, g)
	registerSlash(registries.Slash, verbs)
	registerDoctor(registries.Doctor, g)
	status.Register(registries.Status, g)
	security.Register(registries.Security)
	registerMonitoring(registries.Monitoring, g)
}
