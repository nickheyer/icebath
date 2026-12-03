package loops

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/status"
)

// Loops and heartbeats: prompts that come back to a session on their own through the runner host, set with /loop and /heartbeat, and the
// screen that shows and controls every one of the profile
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	loops := server.Register(registries.Server, registries.Config, registries.Runner.Host())
	runner.Register(registries.Runner, loops)
	slash.Register(registries.Slash, loops)
	app.Register(registries.App)
	status.Register(registries.Status, loops)
	monitoring.Register(registries.Monitoring, registries.Config, loops)
	backup.Register(registries.Backup)
	pause.Register(registries.Pause)
}
