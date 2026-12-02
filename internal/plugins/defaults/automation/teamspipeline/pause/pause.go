package pause

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
)

type held struct {
	teams *pipeline.Pipeline
}

// Registers what the Teams pipeline holds while icebath is paused: the meetings due to be summarized wait, kept as they are, and are
// summarized once the stop is lifted
func Register(registry *pause.Registry, teams *pipeline.Pipeline) {
	registry.Register(held{teams: teams})
}

// The meetings of the profile due to be summarized now
func (h held) Holds(cfg *config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Teams meetings", Waiting: h.teams.Due(cfg),
		Resume: "Meetings told of meanwhile are kept, and summarized once the stop is lifted; the subscriptions are still renewed."}}
}

// Has the pipeline summarize the meetings that waited
func (h held) Resume(context.Context, pause.Stop) {
	h.teams.Wake()
}
