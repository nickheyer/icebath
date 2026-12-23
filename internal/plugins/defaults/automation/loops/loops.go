package loops

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops/status"
)

// Register registers recurring session loops and heartbeats, slash commands, session controls, status, metrics, backup, and pause
// integration.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	loops := server.Register(registries.Server, registries.Config, registries.Runner.Host(), registries.Sessions)
	registerRunner(registries.Runner, loops)
	registerSlash(registries.Slash, loops)
	registerSessions(registries.Sessions, loops)
	status.Register(registries.Status, loops)
	monitoring.Register(registries.Monitoring, registries.Config, loops)
	registerBackup(registries.Backup)
	registerPause(registries.Pause)
}
