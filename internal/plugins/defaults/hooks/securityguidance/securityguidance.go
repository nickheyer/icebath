package securityguidance

import (
	internalconfig "github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/status"
)

// Registers Security guidance: the dangerous code patterns from Anthropic's security-guidance plugin are searched in the content every
// file-writing tool writes. The profile chooses whether the agent gets the guidance for each match with the write's result, or the write is
// refused. /security-guidance shows and changes that choice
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
	verbs := server.Register(registries.Server, registries.Config, g)
	registerSlash(registries.Slash, verbs)
	registerDoctor(registries.Doctor, g)
	status.Register(registries.Status, g)
	security.Register(registries.Security)
	registerMonitoring(registries.Monitoring, g)
}
