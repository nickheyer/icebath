package extensions

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
)

// keeper is the job store extensions reach through the jobs grant.
type keeper struct {
	scheduler *server.Scheduler
}

// Register offers the scheduler to extensions as their job store.
func Register(registry *extensions.Registry, scheduler *server.Scheduler) {
	registry.Register(keeper{scheduler: scheduler})
}

func (keeper) Runtimes() []extensions.Runtime { return nil }

func (keeper) Kinds() []extensions.Kind { return nil }

// EnsureJob returns the stored job named exactly job.Name, creating and scheduling it when none exists.
func (k keeper) EnsureJob(ctx context.Context, cfg *config.Config, job extensions.NamedJob) (extensions.NamedJob, bool, error) {
	named, created, err := k.scheduler.EnsureNamed(ctx, cfg, server.Named{ID: job.ID, Name: job.Name, Prompt: job.Prompt,
		Schedule: job.Schedule, Repeat: job.Repeat, Deliver: job.Deliver, Toolsets: job.Toolsets, Enabled: job.Enabled})
	if ambiguous, ok := errors.AsType[*server.AmbiguousName](err); ok {
		return extensions.NamedJob{}, false, &extensions.AmbiguousJobError{Name: ambiguous.Name, IDs: ambiguous.IDs}
	}
	return extensions.NamedJob{ID: named.ID, Name: named.Name, Prompt: named.Prompt, Schedule: named.Schedule, Repeat: named.Repeat,
		Deliver: named.Deliver, Toolsets: named.Toolsets, Enabled: named.Enabled}, created, err
}

// JobApps returns the chat apps a job, or the scheduled run of session, delivers to.
func (k keeper) JobApps(ctx context.Context, cfg *config.Config, job, session string) ([]string, bool, error) {
	return k.scheduler.Apps(ctx, cfg, job, session)
}

// AgentScheduling reports whether the profile lets a scheduled run schedule jobs itself.
func (keeper) AgentScheduling(cfg *config.Config) bool {
	return cfg != nil && cfg.GetBool(cronconfig.AgentScheduling)
}
