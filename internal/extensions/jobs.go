package extensions

import (
	"context"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// NamedJob is a scheduled job an extension ensures by name.
type NamedJob struct {
	ID, Name, Prompt, Schedule string
	// Runs before the job ends, or 0 to repeat without end.
	Repeat   int
	Deliver  string
	Toolsets []string
	Enabled  bool
}

// AmbiguousJobError reports a job name that more than one stored job carries, so EnsureJob created nothing.
type AmbiguousJobError struct {
	Name string
	IDs  []string
}

func (e *AmbiguousJobError) Error() string {
	return fmt.Sprintf("%d jobs are named %q (%s), so none was created. Rename or delete the extra jobs first.", len(e.IDs), e.Name,
		strings.Join(e.IDs, ", "))
}

// JobKeeper is the job store extensions reach through EnsureJob, JobDeliveries, and JobScheduling.
type JobKeeper interface {
	// EnsureJob returns the stored job named exactly job.Name, creating and scheduling it when none exists, and reports whether it created
	// it. An existing enabled job has its trigger registered again and is returned as stored. Two or more jobs with the name return
	// *AmbiguousJobError.
	EnsureJob(ctx context.Context, cfg *config.Config, job NamedJob) (NamedJob, bool, error)
	// JobApps returns the chat apps a job delivers to right now, lower-cased and in order. With job empty it answers for the scheduled run
	// session belongs to, from that run's own delivery settings. found is false when there is no such job or run.
	JobApps(ctx context.Context, cfg *config.Config, job, session string) (apps []string, found bool, err error)
	// AgentScheduling reports whether the profile lets a scheduled run schedule jobs itself.
	AgentScheduling(cfg *config.Config) bool
}

// keeper returns the registered JobKeeper, or an Unavailable error.
func (h *Extensions) keeper() (JobKeeper, error) {
	keeper, ok := capability[JobKeeper](&h.Registry)
	if !ok {
		return nil, wire.Unavailable("This icebath build has no job scheduler.")
	}
	return keeper, nil
}

// scheduled converts a NamedJob into its wire form.
func scheduled(job NamedJob, created bool) *protocolv1.ScheduledJob {
	return &protocolv1.ScheduledJob{Id: job.ID, Name: job.Name, Prompt: job.Prompt, Schedule: job.Schedule, Enabled: job.Enabled,
		Deliver: job.Deliver, Repeat: int32(job.Repeat), Toolsets: job.Toolsets, Created: created}
}

// ensureJob serves EnsureJob.
func (h *Extensions) ensureJob(ctx context.Context, asker Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.EnsureJob)
	name := asked.GetName()
	switch {
	case name == "" || name != strings.TrimSpace(name):
		return nil, fmt.Errorf("A job name must not be empty or start or end with spaces, because the scheduler could not find it again.")
	case strings.TrimSpace(asked.GetPrompt()) == "":
		return nil, fmt.Errorf("A job needs a prompt.")
	case strings.TrimSpace(asked.GetSchedule()) == "":
		return nil, fmt.Errorf("A job needs a schedule.")
	case asked.GetRepeat() < 0:
		return nil, fmt.Errorf("A job's repeat count cannot be negative.")
	}
	keeper, err := h.keeper()
	if err != nil {
		return nil, err
	}
	job, created, err := keeper.EnsureJob(ctx, asker.Config, NamedJob{Name: name, Prompt: asked.GetPrompt(), Schedule: asked.GetSchedule(),
		Repeat: int(asked.GetRepeat()), Deliver: asked.GetDeliver(), Toolsets: asked.GetToolsets()})
	if err != nil {
		return nil, err
	}
	return scheduled(job, created), nil
}

// jobDeliveries serves JobDeliveries.
func (h *Extensions) jobDeliveries(ctx context.Context, asker Asker, request proto.Message) (proto.Message, error) {
	job := strings.TrimSpace(request.(*protocolv1.JobDeliveries).GetJob())
	session := ""
	if job == "" {
		if session = asker.Session(); session == "" {
			return &protocolv1.JobDelivered{}, nil
		}
	}
	keeper, err := h.keeper()
	if err != nil {
		return nil, err
	}
	apps, found, err := keeper.JobApps(ctx, asker.Config, job, session)
	if err != nil {
		return nil, err
	}
	return &protocolv1.JobDelivered{Found: found, Apps: apps}, nil
}

// jobScheduling serves JobScheduling.
func (h *Extensions) jobScheduling(_ context.Context, asker Asker, _ proto.Message) (proto.Message, error) {
	keeper, ok := capability[JobKeeper](&h.Registry)
	return &protocolv1.Found{On: ok && keeper.AgentScheduling(asker.Config)}, nil
}
