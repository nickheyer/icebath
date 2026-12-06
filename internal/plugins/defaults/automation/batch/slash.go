package batch

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

type commands struct {
	verbs *server.Verbs
}

func registerSlash(registry *slash.Registry, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "batch", Usage: "[list|start|show|rows|stop|continue|remove|distributions|help ...]",
			Help: "Run the agent over a dataset of prompts and keep the trajectories", Run: c.batch},
	}
}

// Runs the words after /batch on the batches of the profile of the session they were typed in. A person a chat app limits to some of its
// commands runs only the verbs that read. A usage error is the answer itself, so the session shows it as it is
func (c commands) batch(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Config: call.Config, Limited: call.Commands != nil}, call.Argument))
}
