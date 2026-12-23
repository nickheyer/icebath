package slash

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
)

type commands struct {
	verbs *server.Verbs
}

func Register(registry *slash.Slash, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "logs", UiAction: slash.OpenView("logs"), Usage: "[list | <log>] [<lines>] [--level <level>] [--component <part>] [--session <id>] [--since <time>] ...",
			Help: "Read masked icebath logs", Run: c.logs},
	}
}

// logs handles /logs commands, granting full log access from an icebath client and profile-scoped admin access elsewhere. An icebath
// client on a connection held to one profile reads that profile's logs alone, as LogsService gives it.
func (c commands) logs(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Config: call.Config, Here: surface.IsInteractive(call.Platform),
		Profiled: !server.Shared(ctx), Limited: call.Commands != nil}, call.Argument))
}
