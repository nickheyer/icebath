package slash

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

// Session source of the terminal app, on the computer icebath runs on, where every log is read
const app = "tui"

type commands struct {
	verbs *server.Verbs
}

func Register(registry *slash.Slash, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "logs", Usage: "[list | <log>] [<lines>] [--level <level>] [--component <part>] [--session <id>] [--since <time>] …",
			Help: "Read the logs of icebath, every secret in them masked", Run: c.logs},
	}
}

// Runs the words after /logs as words of the session or chat they were typed in: the terminal app reads every log of the profile and of the
// icebath folder; anywhere else the command admins read those of the profile alone, as the settings let them. A usage error is the answer
// itself
func (c commands) logs(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Config: call.Config, Here: call.Platform == app, Limited: call.Commands != nil},
		call.Argument))
}
