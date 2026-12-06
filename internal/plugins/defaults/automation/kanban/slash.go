package kanban

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/server"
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
		{Name: "kanban", Usage: "[help|list|show|create|comment|complete|block|unblock|assign|boards ...]",
			Help: "Manage the shared task board", Run: c.kanban},
	}
}

// Runs the words after /kanban on the board as the profile of the session they were typed in, as words typed in a session: the session
// follows what they make, and a person a chat app limits to some of its commands runs only the verbs that read. A usage error is the
// answer itself, so the session shows it as it is rather than under the mark of a refusal
func (c commands) kanban(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID,
		Limited: call.Commands != nil, Chat: true}, "", call.Argument))
}
