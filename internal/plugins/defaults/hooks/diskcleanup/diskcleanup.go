package diskcleanup

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/uninstall"
)

// Disk cleanup: the throwaway files the agent makes, test and scratch scripts, temporary output and caches, tracked as the tools that write
// files and run commands make them, and deleted safely once due: after the reply that made them, on a schedule, or on demand with
// /disk-cleanup and its screen, never what a person changed since, what a git repository tracks or what icebath keeps
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	tidy := cleanup.New(registries.Config, registries.Backup.Host())
	hooks.Register(registries.Hooks, tidy, registries.Tools)
	runner.Register(registries.Runner, registries.Config, tidy)
	verbs := server.Register(registries.Server, registries.Config, tidy)
	slash.Register(registries.Slash, verbs)
	app.Register(registries.App)
	doctor.Register(registries.Doctor, tidy)
	status.Register(registries.Status, tidy)
	security.Register(registries.Security)
	backup.Register(registries.Backup)
	uninstall.Register(registries.Uninstall, tidy)
	monitoring.Register(registries.Monitoring, registries.Config, tidy)
	pause.Register(registries.Pause)
}
