package teamspipeline

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	graph "github.com/lotekrelay/icebath/v2/pkg/msgraph"
)

type subscriptions struct {
	teams *pipeline.Pipeline
}

// registerMsgraph registers Microsoft Graph subscription desires and notification handling.
func registerMsgraph(registry *msgraph.Registry, teams *pipeline.Pipeline) {
	registry.Register(subscriptions{teams: teams})
}

func (s subscriptions) Wants(cfg *config.Config) []msgraph.Want {
	return s.teams.Wants(cfg)
}

func (s subscriptions) Take(ctx context.Context, cfg *config.Config, _ string, notifications []graph.Notification) error {
	return s.teams.Notified(ctx, cfg, notifications)
}
