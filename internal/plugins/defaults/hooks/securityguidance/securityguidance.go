package securityguidance

import (
	internalconfig "github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/status"
)

// Security guidance: the patterns of dangerous code Anthropic's security-guidance plugin knows, looked for in what every tool that writes
// files brings into them, the agent handed the guidance of each with the write's result, or the write refused, as the profile chooses;
// /security-guidance and its screen to see and change it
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
	slash.Register(registries.Slash, verbs)
	app.Register(registries.App)
	doctor.Register(registries.Doctor, g)
	status.Register(registries.Status, g)
	security.Register(registries.Security)
	monitoring.Register(registries.Monitoring, g)
}
