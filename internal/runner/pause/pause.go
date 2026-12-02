package pause

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type held struct {
	runner *runner.Runner
}

// Registers what the runs nobody types into hold while icebath is paused, and hands the runner the stop: runs wait for their turn,
// deliveries wait to go, and the runs going on are stopped as a stop comes into force
func Register(host *pause.Pause, rn *runner.Runner) {
	host.Register(held{runner: rn})
	rn.Pausing(host.Held)
}

// The runs of the profile waiting for their turn, in all and by what started them
func (h held) Holds(cfg *config.Config) []pause.Hold {
	waiting := h.runner.Awaiting(cfg.Profile())
	total := 0
	for _, n := range waiting {
		total += n
	}
	holds := []pause.Hold{{Title: "Runs nobody types into", Waiting: total,
		Resume: "Runs of jobs, webhooks, loops, the board and the rest wait for their turn and start once the stop is lifted, and their " +
			"results wait to be delivered."}}
	titles := map[string]string{}
	for _, source := range h.runner.Sources() {
		titles[source.Name] = source.Title
	}
	for _, source := range slices.Sorted(maps.Keys(waiting)) {
		holds = append(holds, pause.Hold{Title: cmp.Or(titles[source], source), Resume: "Waits for its turn.", Waiting: waiting[source]})
	}
	return holds
}

// Stops the runs going on of the scope of the stop, which features that start runs take as work cut off that waits its turn again
func (h held) Halt(_ context.Context, stop pause.Stop) int {
	why := strs.Capital(stop.Scope()) + " was paused"
	if since := stop.Since(); since != "" {
		why += " " + since
	}
	return h.runner.Halt(stop.Profile, why+", so the run was stopped. It waits for its turn again where what started it allows.")
}

// Wakes the runs and deliveries waiting, each going on once no stop holds its profile
func (h held) Resume(context.Context, pause.Stop) {
	h.runner.Unheld()
}
