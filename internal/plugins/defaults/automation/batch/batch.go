package batch

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/status"
)

// Registers Batches: the agent runs over a dataset of prompts. Each row is its own run through the runner host, with toolsets sampled from a
// distribution. Every row's trajectory is kept and combined with its tool statistics, and a stopped batch continues from the row it reached.
// It also adds /batch and the batches programs run over the HTTP API
func Register(registries *plugins.Registries) {
	config.Register(registries.Config, server.Choices)
	batches := server.Register(registries.Server, registries.Config, registries.Runner.Host(), registries.Tools, registries.Terminal.Host(),
		registries.Trajectories)
	verbs := server.NewVerbs(batches)
	registerRunner(registries.Runner, batches)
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
