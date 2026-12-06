package teamspipeline

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	graph "github.com/nickheyer/icebath/v2/pkg/msgraph"
)

type subscriptions struct {
	teams *pipeline.Pipeline
}

// The meetings Microsoft tells the pipeline of: a subscription of each resource the settings name while summaries are on, kept by the
// keeper of Microsoft Graph, and each notification the receiver takes made a job
func registerMsgraph(registry *msgraph.Registry, teams *pipeline.Pipeline) {
	registry.Register(subscriptions{teams: teams})
}

func (s subscriptions) Wants(cfg *config.Config) []msgraph.Want {
	return s.teams.Wants(cfg)
}

func (s subscriptions) Take(ctx context.Context, cfg *config.Config, _ string, notifications []graph.Notification) error {
	return s.teams.Notified(ctx, cfg, notifications)
}
