package webhooks

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/graph"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/status"
)

// Registers Webhooks: addresses where other services post events. Each event becomes an agent run, a message delivered unchanged, or a
// scheduled job run through the runner host. It adds the single listener on this computer that takes the events and the webhook kinds:
// signed events that services post, and Microsoft Graph change notifications, kept subscribed through the single Graph keeper
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	hooks := server.Register(registries.Server, registries.Config, registries.Runner.Host())
	graph.Register(hooks, registries.Graph)
	registerRunner(registries.Runner, hooks)
	doctor.Register(registries.Doctor, hooks, registries.Runner.Host())
	status.Register(registries.Status, hooks)
	security.Register(registries.Security, hooks)
	monitoring.Register(registries.Monitoring, registries.Config, hooks)
	registerBackup(registries.Backup)
	registerPause(registries.Pause, hooks)
}
