package webhooks

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/graph"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/status"
)

// Webhooks: addresses other services post events to, each event a run of the agent, a message delivered as it is or a scheduled job run
// through the runner host, the one listener of this computer that takes them, the kinds of webhook (the signed events services post, and
// the change notifications of Microsoft Graph, kept subscribed through the one keeper of Graph), and the screen a person manages them on
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	hooks := server.Register(registries.Server, registries.Config, registries.Runner.Host())
	graph.Register(hooks, registries.Graph)
	runner.Register(registries.Runner, hooks)
	app.Register(registries.App)
	doctor.Register(registries.Doctor, hooks, registries.Runner.Host())
	status.Register(registries.Status, hooks)
	security.Register(registries.Security, hooks)
	monitoring.Register(registries.Monitoring, registries.Config, hooks)
	backup.Register(registries.Backup)
	pause.Register(registries.Pause, hooks)
}
