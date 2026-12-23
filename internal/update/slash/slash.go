package slash

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/update/server"
)

type commands struct {
	verbs *server.Verbs
}

func Register(registry *slash.Slash, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "update", UiAction: slash.OpenView("update"), Usage: "[check|plan|channel|channels|history|show|settle|fleet|restart|id] [--yes] [--force] [--channel <name>] ...",
			Help: "Update icebath to the latest build on its channel", Run: c.update},
	}
}

// update runs /update with the caller's profile and permission scope.
func (c commands) update(ctx context.Context, call *slash.Call) (string, error) {
	by := "slash"
	if call.From(ctx).Chat {
		by = "chat"
	}
	return slash.Answered(c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), By: by, Limited: call.Commands != nil,
		Session: call.SessionID}, call.Argument))
}
