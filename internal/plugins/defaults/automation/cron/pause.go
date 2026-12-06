package cron

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
)

type held struct {
	scheduler *server.Scheduler
}

// Registers what the scheduled jobs hold while icebath is paused: the scheduler passes over a profile a stop holds, so no job of it starts
func registerPause(registry *pause.Registry, scheduler *server.Scheduler) {
	registry.Register(held{scheduler: scheduler})
}

// The jobs of the profile due now, which wait for the stop to be lifted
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
		Resume: "Jobs due in the meantime run late or are skipped when the stop is lifted, following each job's catch-up and grace settings."}}
}
