package webhooks

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/graph"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/tools"
)

// Register wires up webhook configuration, HTTP ingress, Microsoft Graph subscriptions, the agent's webhook tool, and plugin services.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	hooks := server.Register(registries.Server, registries.Config, registries.Runner.Host())
	// Webhook, listener and delivery journal changes raise a change signal, so a watch of a profile's webhooks or of their deliveries
	// sends its answer again at once.
	hooks.Changing(registries.Changes)
	// Serve chat apps that publish to the shared listener, and tell the gateway where that listener is reachable.
	if gw := registries.Gateway.Host(); gw != nil {
		hooks.SetIngress(gw)
		gw.SetIngress(hooks.Base)
	}
	graph.Register(hooks, registries.Graph)
	registerRunner(registries.Runner, hooks)
	tools.Register(registries.Tools, hooks)
	doctor.Register(registries.Doctor, hooks, registries.Runner.Host())
	slash.Register(registries.Slash, hooks, status.Register(registries.Status, hooks))
	security.Register(registries.Security, hooks)
	monitoring.Register(registries.Monitoring, registries.Config, hooks)
	registerBackup(registries.Backup)
	registerPause(registries.Pause, hooks)
}
