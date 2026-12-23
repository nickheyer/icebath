package cron

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

type cronRunner struct {
	*server.Scheduler
}

func (r cronRunner) Stop(profile string) error {
	return server.Distributor{Scheduler: r.Scheduler}.Delete(profile)
}

// registerRunner registers the scheduler with the runner host to drive scheduled jobs, webhook jobs, and blueprint templates, and the
// inbox delivery target.
func registerRunner(registry *runner.Registry, scheduler *server.Scheduler) {
	registry.Register(cronRunner{Scheduler: scheduler})
	registry.Register(server.InboxTarget{Scheduler: scheduler})
}
