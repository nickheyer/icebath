package batch

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/api"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/status"
)

// Register registers the Batches plugin, which executes dataset prompts through the runner host with sampled toolsets,
// saves per-row trajectories and tool statistics, and exposes /batch commands and HTTP API routes.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config, server.Choices)
	batches := server.Register(registries.Server, registries.Config, registries.Runner.Host(), registries.Tools, registries.Terminal.Host(),
		registries.Trajectories)
	verbs := server.NewVerbs(batches)
	registerRunner(registries.Runner, batches)
	registerProfile(registries.Profile, batches)
	registerSlash(registries.Slash, verbs)
	api.Register(registries.API, batches, verbs)
	doctor.Register(registries.Doctor, batches, registries.Provider, registries.Models)
	status.Register(registries.Status, batches)
	security.Register(registries.Security)
	monitoring.Register(registries.Monitoring, batches)
	registerBackup(registries.Backup)
	registerUninstall(registries.Uninstall)
	registerTrajectories(registries.Trajectories, batches)
}
