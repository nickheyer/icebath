package loops

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/status"
)

// Loops and heartbeats: prompts that come back to a session on their own through the runner host, set with /loop and /heartbeat, and the
// screen that shows and controls every one of the profile
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	loops := server.Register(registries.Server, registries.Config, registries.Runner.Host())
	registerRunner(registries.Runner, loops)
	registerSlash(registries.Slash, loops)
	app.Register(registries.App)
	status.Register(registries.Status, loops)
	monitoring.Register(registries.Monitoring, registries.Config, loops)
	registerBackup(registries.Backup)
	registerPause(registries.Pause)
}
