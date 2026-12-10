package teamspipeline

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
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

// Resume wakes the pipeline to process any meetings queued during pause.
func (h held) Resume(context.Context, pause.Stop) {
	h.teams.Wake()
}
