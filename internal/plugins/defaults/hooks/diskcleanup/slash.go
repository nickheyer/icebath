package diskcleanup

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/server"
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
		{Name: server.Command, UiAction: slash.OpenView(server.Command), Usage: "[status|dry-run|run|deep|delete|track|forget ...]", Help: "Track and clean up temporary agent-created files",
			Run: c.run},
	}
}

// run executes a /disk-cleanup slash command for the active profile and working directory.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Limited: call.Commands != nil, Cwd: call.Cwd},
		call.Argument))
}
