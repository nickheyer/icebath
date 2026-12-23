package pause

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type held struct {
	runner *runner.Runner
}

// Register registers the pause handler so pausing halts active runs and queues new runs and deliveries.
func Register(host *pause.Pause, rn *runner.Runner) {
	host.Register(held{runner: rn})
	rn.Pausing(host.Held)
}

// Holds reports the count of queued background runs for the profile, in total and grouped by source.
func (h held) Holds(cfg *config.Config) []pause.Hold {
	waiting := h.runner.Awaiting(cfg.Profile())
	total := 0
	for _, n := range waiting {
		total += n
	}
	holds := []pause.Hold{{Title: "Background runs", Waiting: total,
		Resume: "Scheduled jobs, webhooks, loops, and board runs are queued until resumed."}}
	titles := map[string]string{}
	for _, source := range h.runner.Sources() {
		titles[source.Name] = source.Title
	}
	for _, source := range slices.Sorted(maps.Keys(waiting)) {
		holds = append(holds, pause.Hold{Title: cmp.Or(titles[source], source), Resume: "Queued.", Waiting: waiting[source]})
	}
	return holds
}

// Halt stops all active runs matching the pause scope and returns the number stopped.
func (h held) Halt(_ context.Context, stop pause.Stop) int {
	why := strs.Capital(stop.Scope()) + " was paused"
	if since := stop.Since(); since != "" {
		why += " " + since
	}
	return h.runner.Halt(stop.Profile, why+", so the run was stopped. Queued work will resume where supported.")
}

// Resume wakes queued runs and deliveries after a pause ends.
func (h held) Resume(context.Context, pause.Stop) {
	h.runner.Unheld()
}
