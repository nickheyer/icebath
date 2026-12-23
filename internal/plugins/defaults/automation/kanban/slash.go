package kanban

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/server"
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
		{Name: "kanban", UiAction: slash.OpenView("kanban"), Usage: "[help|list|show|create|comment|complete|block|unblock|assign|boards ...]",
			Help: "Manage the shared task board", Run: c.kanban},
	}
}

// kanban executes a /kanban command in the session's profile, returning usage errors as plain answers.
func (c commands) kanban(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID,
		Limited: call.Commands != nil, Chat: true}, "", call.Argument))
}
