package cron

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// registerRunner registers the scheduler with the runner host to drive scheduled jobs, webhook jobs, and blueprint templates, and the
// inbox delivery target.
func registerRunner(registry *runner.Registry, scheduler *server.Scheduler) {
	registry.Register(scheduler)
	registry.Register(server.InboxTarget{Scheduler: scheduler})
}
