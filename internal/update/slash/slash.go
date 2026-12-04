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

// Runs the words after /update as words of the session or chat they were typed in: a chat app's person limited to some commands runs only
// the words that read, and an update that would move back or close windows asks first by its answer. A usage error is the answer itself
func (c commands) update(ctx context.Context, call *slash.Call) (string, error) {
	by := "slash"
	if call.Picks {
		by = "chat"
	}
	return slash.Answered(c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), By: by, Limited: call.Commands != nil, Chat: true},
		call.Argument))
}
