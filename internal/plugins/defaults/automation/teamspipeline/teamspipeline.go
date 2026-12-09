package teamspipeline

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/status"
)

// Registers the Teams pipeline. A Microsoft Graph subscription reports each Teams meeting's transcript. The single Graph keeper and receiver
// renews that subscription and takes in its notifications. The pipeline finds the meeting, reads its transcript (or turns its recording
// into text when no transcript exists), summarizes it with a helper model and delivers it to the places the profile chose, the Teams chat
// app among them. Jobs and retries survive restarts. It also adds /teams-pipeline
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	teams := pipeline.New(registries.Config, registries.Runner.Host(), registries.Speech.Host(), registries.Graph,
		pipeline.Helpers{Tasks: registries.Auxiliary, Providers: registries.Provider, Transports: registries.Transport,
			Credentials: registries.Credentials})
	registerMsgraph(registries.Graph, teams)
	registerAuxiliary(registries.Auxiliary)
	registerRunner(registries.Runner, teams)
	server.Register(registries.Server, registries.Config, teams)
	registerSlash(registries.Slash, registries.Config, teams)
	doctor.Register(registries.Doctor, teams)
	status.Register(registries.Status, teams)
	security.Register(registries.Security)
	monitoring.Register(registries.Monitoring, teams)
	registerBackup(registries.Backup)
	registerPause(registries.Pause, teams)
}
