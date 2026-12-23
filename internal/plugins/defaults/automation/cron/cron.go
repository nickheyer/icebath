package cron

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/api"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/extensions"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/migrate"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/tools"
)

// Register initializes scheduled job configuration, runner integration, tools, API, diagnostics, and monitoring.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config, registries.Runner.Host())
	scheduler := server.Register(registries.Server, registries.Config, registries.Runner.Host(), registries.Skills, registries.Tools)
	scheduler.Hearing(registries.Hooks.Host())
	// Writes to a profile's jobs or inbox raise a change signal, so clients refetch the list instead of polling.
	scheduler.Changing(registries.Changes)
	registerHooks(registries.Hooks)
	scheduler.Pinning(registries.Provider, registries.Models.Host())
	// A job pinned to a provider the profile renames or removes, and a delay its rate limit put on jobs, follow the change.
	registries.Provider.Register(server.JobPins{Scheduler: scheduler})
	// Saved jobs pass the lifecycle guard, so no job can stop or restart the server it runs in.
	scheduler.Guarding(registries.Approvals.Host())
	// The triage stage and tool score items on their own helper model task.
	scheduler.Helping(registries.Auxiliary, registries.Provider, registries.Transport, registries.Credentials)
	registries.Auxiliary.Register(scheduler)
	registerRunner(registries.Runner, scheduler)
	// The repositories of jobs' working folders join periodic worktree upkeep.
	registries.Worktrees.Register(server.JobRepos{})
	slash.Register(registries.Slash, registries.Config, scheduler, registries.Sessions)
	tools.Register(registries.Tools, scheduler)
	api.Register(registries.API, scheduler)
	doctor.Register(registries.Doctor, scheduler, registries.Provider, registries.Models)
	status.Register(registries.Status, scheduler)
	registerBackup(registries.Backup)
	migrate.Register(registries.Migrate, scheduler)
	monitoring.Register(registries.Monitoring, registries.Config, scheduler, registries.Runner.Host())
	registerPause(registries.Pause, scheduler)
	// A profile distribution's jobs.json merges into the profile's jobs instead of replacing them, and a deleted profile's scheduler state
	// is forgotten.
	registries.Profile.Register(server.Distributor{Scheduler: scheduler})
	// The session host asks the inbox which sessions it files, so a continued inbox run keeps its own read state.
	registries.Sessions.Register(server.InboxTarget{Scheduler: scheduler})
	// Extensions with the jobs grant ensure their jobs and read where jobs deliver through the scheduler.
	extensions.Register(registries.Extensions, scheduler)
}
