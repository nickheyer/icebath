package cron

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The scheduler starts the runs of jobs, works on the profiles whose schedules this icebath runs, runs the jobs webhooks fire and offers
// the catalog of blueprints
func registerRunner(registry *runner.Registry, scheduler *server.Scheduler) {
	registry.Register(scheduler)
}
