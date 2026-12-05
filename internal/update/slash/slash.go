package slash

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/update/server"
)

type commands struct {
	verbs *server.Verbs
}

func Register(registry *slash.Slash, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "update", Usage: "[check|plan|channel|channels|history|show|settle|id] [--yes] [--channel <name>] [--backup|--no-backup] ...",
			Help: "Update icebath to the newest build of its channel", Run: c.update},
	}
}

// update runs the arguments after /update for the session or chat they were typed in: a chat app user limited to some commands runs only
// the reading arguments, and an update that would downgrade or close windows asks first in its answer. A usage error is the answer.
func (c commands) update(ctx context.Context, call *slash.Call) (string, error) {
	by := "slash"
	if call.Picks {
		by = "chat"
	}
	return slash.Answered(c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), By: by, Limited: call.Commands != nil},
		call.Argument))
}
