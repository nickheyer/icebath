package batch

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

type commands struct {
	verbs *server.Verbs
}

func registerSlash(registry *slash.Registry, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "batch", Aliases: []string{"batches"}, UiAction: slash.OpenView("batch"), Usage: "[list|start|show|rows|stop|continue|remove|distributions|help ...]",
			Help: "Run the agent over a dataset of prompts and keep the trajectories", Run: c.batch},
	}
}

// batch executes /batch commands for the active profile, restricting limited chat callers to read-only operations.
func (c commands) batch(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Config: call.Config, Limited: call.Commands != nil, Session: call.SessionID}, call.Argument))
}
