package slash

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	trajectoriesserver "github.com/lotekrelay/icebath/v2/internal/trajectories/server"
)

type commands struct {
	verbs *trajectoriesserver.Verbs
}

func Register(host *slash.Slash, verbs *trajectoriesserver.Verbs) {
	host.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "trajectory", Aliases: []string{"trajectories"}, UiAction: slash.OpenView("trajectory"), Usage: "[list|save|upload|compress|jobs|show|stop|continue|remove|help ...]",
			Help: "Save sessions as training trajectories and compress them to a token budget", Run: c.trajectory},
	}
}

// trajectory dispatches /trajectory commands, enforcing read-only access in restricted chats.
func (c commands) trajectory(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, trajectoriesserver.From{Config: call.Config, Limited: call.Commands != nil}, call.Argument))
}
