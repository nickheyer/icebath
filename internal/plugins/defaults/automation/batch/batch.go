package batch

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/status"
)

// Batches: the agent run over a dataset of prompts, each row a run of its own through the runner host with toolsets sampled from a
// distribution, every row's trajectory kept and combined with the statistics of its tools, a batch stopped and continued where it was;
// /batch, the screen a user starts and follows them on, and the batches programs run over the HTTP API
func Register(registries *plugins.Registries) {
	config.Register(registries.Config, server.Choices)
	batches := server.Register(registries.Server, registries.Config, registries.Runner.Host(), registries.Tools, registries.Terminal.Host(),
		registries.Trajectories)
	verbs := server.NewVerbs(batches)
	registerRunner(registries.Runner, batches)
	registerSlash(registries.Slash, verbs)
	api.Register(registries.API, batches, verbs)
	app.Register(registries.App)
	doctor.Register(registries.Doctor, batches, registries.Provider, registries.Models)
	status.Register(registries.Status, batches)
	security.Register(registries.Security)
	monitoring.Register(registries.Monitoring, batches)
	registerBackup(registries.Backup)
	registerUninstall(registries.Uninstall)
	registerTrajectories(registries.Trajectories, batches)
}
