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

// Register wires up Langfuse tracing hooks, background exporter, APIs, diagnostics, and settings.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	traced := traces.New(registries.Config, registries.Runner.Host())
	hooks.Register(registries.Hooks, traced)
	registerRunner(registries.Runner, traced)
	registerProfile(registries.Profile, traced)
	server.Register(registries.Server, registries.Config, traced)
	slash.Register(registries.Slash, registries.Config, traced)
	doctor.Register(registries.Doctor, traced, registries.Runner.Host())
	status.Register(registries.Status, traced)
	security.Register(registries.Security)
	monitoring.Register(registries.Monitoring, registries.Config, traced)
	registerBackup(registries.Backup)
	uninstall.Register(registries.Uninstall, registries.Config)
}
