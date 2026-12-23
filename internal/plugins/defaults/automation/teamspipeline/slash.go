package teamspipeline

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/words"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

type commands struct {
	config *config.Config
	teams  *pipeline.Pipeline
}

func registerSlash(registry *slash.Registry, cfg *config.Config, teams *pipeline.Pipeline) {
	registry.Register(commands{config: cfg, teams: teams})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "teams-pipeline", UiAction: slash.OpenView("teams-pipeline"), Usage: strings.TrimPrefix(words.Usage, "/teams-pipeline "),
		Help: "View and manage Microsoft Teams meeting summaries and subscriptions", Run: c.run}}
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	return words.Run(ctx, c.teams, c.config.In(call.Config.Profile()), call.Argument, call.Platform)
}
