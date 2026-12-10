package slash

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

// app is the platform name for the local terminal app.
const app = "tui"

type commands struct {
	verbs *server.Verbs
}

func Register(registry *slash.Slash, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "logs", Usage: "[list | <log>] [<lines>] [--level <level>] [--component <part>] [--session <id>] [--since <time>] ...",
			Help: "Read masked icebath logs", Run: c.logs},
	}
}

// logs handles /logs commands, granting full log access from the local terminal app and profile-scoped admin access elsewhere.
func (c commands) logs(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Config: call.Config, Here: call.Platform == app, Limited: call.Commands != nil},
		call.Argument))
}
