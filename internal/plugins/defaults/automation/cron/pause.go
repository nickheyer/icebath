package cron

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
)

type held struct {
	scheduler *server.Scheduler
}

// registerPause registers the pause hold provider so paused profiles do not start scheduled jobs.
func registerPause(registry *pause.Registry, scheduler *server.Scheduler) {
	registry.Register(held{scheduler: scheduler})
}

// Holds counts enabled jobs that are currently due while paused.
func (h held) Holds(cfg *config.Config) []pause.Hold {
	waiting := -1
	if jobs, err := h.scheduler.List(cfg); err == nil {
		waiting = 0
		now := time.Now()
		for _, job := range jobs {
			if job.Runnable() && !job.NextRunAt.IsZero() && job.NextRunAt.Before(now) {
				waiting++
			}
		}
	}
	return []pause.Hold{{Title: "Scheduled jobs", Waiting: waiting,
		Resume: "Jobs due during the pause run late or are skipped when resumed, according to each job's catch-up and grace settings."}}
}
