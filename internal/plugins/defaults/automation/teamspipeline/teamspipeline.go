package teamspipeline

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/msgraph"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/status"
)

// Teams pipeline: Microsoft tells of each Teams meeting's transcript through a subscription of Microsoft Graph, kept renewed and taken
// in by the one keeper and receiver of Graph. The meeting is found, its transcript read (its recording turned into text when it has none),
// summarized by a helper model and delivered where the profile wants it, through the Teams chat app among other places. Jobs and retries
// kept across restarts; /teams-pipeline and the Teams meetings screen
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	teams := pipeline.New(registries.Config, registries.Runner.Host(), registries.Speech.Host(), registries.Graph,
		pipeline.Helpers{Tasks: registries.Auxiliary, Providers: registries.Provider, Transports: registries.Transport,
			Credentials: registries.Credentials})
	msgraph.Register(registries.Graph, teams)
	auxiliary.Register(registries.Auxiliary)
	runner.Register(registries.Runner, teams)
	server.Register(registries.Server, registries.Config, teams)
	slash.Register(registries.Slash, registries.Config, teams)
	app.Register(registries.App)
	doctor.Register(registries.Doctor, teams)
	status.Register(registries.Status, teams)
	security.Register(registries.Security)
	monitoring.Register(registries.Monitoring, teams)
	backup.Register(registries.Backup)
	pause.Register(registries.Pause, teams)
}
