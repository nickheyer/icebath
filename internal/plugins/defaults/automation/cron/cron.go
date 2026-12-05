package cron

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/migrate"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/tools"
)

// Scheduled jobs: prompts the agent runs on a schedule through the runner host, the cronjob tool the agent schedules them with, the screen
// a user manages them on, how a window shows the tool, and the jobs programs manage over the HTTP API
func Register(registries *plugins.Registries) {
	config.Register(registries.Config, registries.Runner.Host())
	scheduler := server.Register(registries.Server, registries.Config, registries.Runner.Host(), registries.Skills, registries.Tools)
	scheduler.Hearing(registries.Hooks.Host())
	hooks.Register(registries.Hooks)
	scheduler.Pinning(registries.Provider, registries.Models.Host())
	runner.Register(registries.Runner, scheduler)
	slash.Register(registries.Slash, registries.Config, scheduler, registries.Sessions)
	tools.Register(registries.Tools, scheduler)
	api.Register(registries.API, scheduler)
	app.Register(registries.App, registries.Views)
	doctor.Register(registries.Doctor, scheduler, registries.Runner.Host(), registries.Provider, registries.Models)
	status.Register(registries.Status, scheduler)
	backup.Register(registries.Backup)
	migrate.Register(registries.Migrate, scheduler)
	monitoring.Register(registries.Monitoring, registries.Config, scheduler, registries.Runner.Host())
	pause.Register(registries.Pause, scheduler)
}
