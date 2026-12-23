// Package pause stops trajectory compressions when a pause stops active work and continues them when it is lifted.
package pause

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type held struct {
	trajectories *trajectories.Trajectories
}

// Register registers the pause handler so a pause that stops active work stops running compressions, and lifting it continues them.
func Register(host *pause.Pause, tj *trajectories.Trajectories) {
	host.Register(held{trajectories: tj})
}

// Holds reports how many profile compressions were interrupted and are waiting to resume.
func (h held) Holds(cfg *config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Trajectory compression", Waiting: h.trajectories.Interrupted(cfg),
		Resume: "Interrupted compressions continue when icebath is resumed."}}
}

// Halt stops the running compressions the pause covers and returns how many it stopped.
func (h held) Halt(_ context.Context, stop pause.Stop) int {
	why := strs.Capital(stop.Scope()) + " was paused"
	if since := stop.Since(); since != "" {
		why += " " + since
	}
	return h.trajectories.Halt(stop.Profile, why+", so the compression was stopped. It continues when icebath is resumed.")
}

// Resume continues interrupted compressions after a pause ends. A profile another pause still covers keeps its jobs.
func (h held) Resume(context.Context, pause.Stop) {
	h.trajectories.Wake()
}
