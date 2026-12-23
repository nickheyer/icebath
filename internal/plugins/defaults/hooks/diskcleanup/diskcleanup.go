package diskcleanup

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/runner"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/status"
)

// Register enables disk cleanup tracking and scheduled deletion of temporary agent-created files while preserving user-modified,
// Git-tracked, and protected files.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	tidy := cleanup.New(registries.Config, registries.Backup.Host())
	hooks.Register(registries.Hooks, tidy, registries.Tools, registries.Runner)
	runner.Register(registries.Runner, registries.Config, tidy)
	registerProfile(registries.Profile, tidy)
	verbs := server.Register(registries.Server, registries.Config, tidy)
	registerSlash(registries.Slash, verbs)
	doctor.Register(registries.Doctor, tidy)
	status.Register(registries.Status, tidy)
	security.Register(registries.Security)
	registerBackup(registries.Backup)
	registerUninstall(registries.Uninstall, tidy)
	monitoring.Register(registries.Monitoring, registries.Config, tidy)
	registerPause(registries.Pause, tidy)
}
