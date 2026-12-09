package langfuse

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/uninstall"
)

// Registers Langfuse: a profile's sessions are traced to a Langfuse project the user owns, after they set its keys and turn it on. Each turn
// is a trace, each model call a generation, and each tool call, subagent and helper call an observation. A runner service sends them in the
// background from the data at the hook points
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	traced := traces.New(registries.Config, registries.Runner.Host())
	hooks.Register(registries.Hooks, traced)
	registerRunner(registries.Runner, traced)
	server.Register(registries.Server, registries.Config, traced)
	slash.Register(registries.Slash, registries.Config, traced)
	doctor.Register(registries.Doctor, traced, registries.Runner.Host())
	status.Register(registries.Status, traced)
	security.Register(registries.Security)
	monitoring.Register(registries.Monitoring, registries.Config, traced)
	registerBackup(registries.Backup)
	uninstall.Register(registries.Uninstall, registries.Config)
}
