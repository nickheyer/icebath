package teamspipeline

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
)

type held struct {
	teams *pipeline.Pipeline
}

// registerPause registers the pause handler so pending meeting jobs wait until pause is lifted.
func registerPause(registry *pause.Registry, teams *pipeline.Pipeline) {
	registry.Register(held{teams: teams})
}

// Holds reports pending meeting jobs delayed by the current pause.
func (h held) Holds(cfg *config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Teams meetings", Waiting: h.teams.Due(cfg),
		Resume: "Meetings reported while paused are queued and summarized when pause is lifted. Subscriptions continue to renew."}}
}

// Halt interrupts active meeting jobs matching the pause scope and re-queues them for resume.
func (h held) Halt(_ context.Context, stop pause.Stop) int {
	return h.teams.Halt(stop.Profile)
}

// Resume wakes the pipeline to process any meetings queued during pause.
func (h held) Resume(context.Context, pause.Stop) {
	h.teams.Wake()
}
