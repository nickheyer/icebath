package teamspipeline

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/status"
)

// Register wires up the Teams meeting summary pipeline, its Graph subscriptions,
// helper task, slash commands, status/doctor checks, and API server.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	teams := pipeline.New(registries.Config, registries.Runner.Host(), registries.Speech.Host(), registries.Graph,
		pipeline.Helpers{Tasks: registries.Auxiliary, Providers: registries.Provider, Transports: registries.Transport,
			Credentials: registries.Credentials})
	registerMsgraph(registries.Graph, teams)
	registerAuxiliary(registries.Auxiliary)
	registerRunner(registries.Runner, teams)
	registerProfile(registries.Profile, teams)
	server.Register(registries.Server, registries.Config, teams)
	registerSlash(registries.Slash, registries.Config, teams)
	doctor.Register(registries.Doctor, teams)
	status.Register(registries.Status, teams)
	security.Register(registries.Security)
	monitoring.Register(registries.Monitoring, teams)
	registerBackup(registries.Backup)
	registerPause(registries.Pause, teams)
}
