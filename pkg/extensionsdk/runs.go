package extensionsdk

import (
	"context"
	"time"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// ServedRun is the unattended run, such as a scheduled job's run, that a call from icebath acts for.
type ServedRun struct {
	// ID is the run id, unique per run.
	ID string
	// Source names what started the run (such as "cron") and Origin what it runs for (such as the job id).
	Source, Origin string
	// Title is the run's user-visible label, such as the job's name.
	Title   string
	Profile string
	// Scheduled is the scheduled instant the run serves, zero for a run off the schedule such as a manual run.
	Scheduled time.Time
	// Started is when the run began running after its claim, zero while it waits for a slot.
	Started time.Time
	// Apps lists the chat apps the run delivers to as they stood when it began, lower-cased and once each; local delivery is not listed.
	Apps []string
}

// CurrentRun returns the unattended run the call being handled acts for. found is false outside any run and for a call made for a
// delegated subagent of a run, which is not the run itself. Call it with the context icebath passed to the handler.
//
//	run, found, err := host.CurrentRun(ctx)
//	if err == nil && found && run.Source == "cron" {
//		return "Running for scheduled job " + run.Origin + ".", nil
//	}
func (h *host) CurrentRun(ctx context.Context) (run ServedRun, found bool, err error) {
	var out protocolv1.RunServed
	if err = h.request(ctx, &protocolv1.CurrentRun{}, &out); err != nil || !out.GetFound() {
		return ServedRun{}, false, err
	}
	run = ServedRun{ID: out.GetId(), Source: out.GetSource(), Origin: out.GetOrigin(), Title: out.GetTitle(), Profile: out.GetProfile(),
		Apps: out.GetApps()}
	if out.GetScheduled() != nil {
		run.Scheduled = out.GetScheduled().AsTime()
	}
	if out.GetStarted() != nil {
		run.Started = out.GetStarted().AsTime()
	}
	return run, true, nil
}
