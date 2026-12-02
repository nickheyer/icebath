package langfuse

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/uninstall"
)

// Langfuse: the sessions of a profile traced to a Langfuse project the person owns, once they set its keys and turned it on: a trace per
// turn, a generation per model call, an observation per tool call, subagent and helper call, sent in the background by a service of the
// runner from what the hook points tell
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	traced := traces.New(registries.Config, registries.Runner.Host())
	hooks.Register(registries.Hooks, traced)
	runner.Register(registries.Runner, traced)
	server.Register(registries.Server, registries.Config, traced)
	slash.Register(registries.Slash, registries.Config, traced)
	app.Register(registries.App)
	doctor.Register(registries.Doctor, traced, registries.Runner.Host())
	status.Register(registries.Status, traced)
	security.Register(registries.Security)
	monitoring.Register(registries.Monitoring, registries.Config, traced)
	backup.Register(registries.Backup)
	uninstall.Register(registries.Uninstall, registries.Config)
}
