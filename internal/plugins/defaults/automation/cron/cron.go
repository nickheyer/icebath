package cron

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/migrate"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/tools"
)

// Register initializes scheduled job configuration, runner integration, tools, API, diagnostics, and monitoring.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config, registries.Runner.Host())
	scheduler := server.Register(registries.Server, registries.Config, registries.Runner.Host(), registries.Skills, registries.Tools)
	scheduler.Hearing(registries.Hooks.Host())
	registerHooks(registries.Hooks)
	scheduler.Pinning(registries.Provider, registries.Models.Host())
	registerRunner(registries.Runner, scheduler)
	slash.Register(registries.Slash, registries.Config, scheduler, registries.Sessions)
	tools.Register(registries.Tools, scheduler)
	api.Register(registries.API, scheduler)
	doctor.Register(registries.Doctor, scheduler, registries.Runner.Host(), registries.Provider, registries.Models)
	status.Register(registries.Status, scheduler)
	registerBackup(registries.Backup)
	migrate.Register(registries.Migrate, scheduler)
	monitoring.Register(registries.Monitoring, registries.Config, scheduler, registries.Runner.Host())
	registerPause(registries.Pause, scheduler)
}
