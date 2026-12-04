package slash

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	trajectoriesserver "github.com/nickheyer/icebath/v2/internal/trajectories/server"
)

type commands struct {
	verbs *trajectoriesserver.Verbs
}

func Register(host *slash.Slash, verbs *trajectoriesserver.Verbs) {
	host.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "trajectory", Usage: "[list|save|upload|compress|jobs|show|stop|continue|remove|help ...]",
			Help: "Keep sessions as trajectories for training and compress them to a token budget", Run: c.trajectory},
	}
}

// Runs the words after /trajectory on the trajectories of the profile of the session they were typed in. A person a chat app limits to
// some of its commands runs only the verbs that read. A usage error is the answer itself, so the session shows it as it is
func (c commands) trajectory(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, trajectoriesserver.From{Config: call.Config, Limited: call.Commands != nil}, call.Argument))
}
