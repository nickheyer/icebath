package diskcleanup

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/server"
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
		{Name: server.Command, UiAction: slash.OpenView(server.Command), Usage: server.Usage, Help: "Track and clean up temporary agent-created files",
			Run: c.run, Values: c.verbs.Values, Sessionless: true},
	}
}

// run executes a /disk-cleanup slash command for the session profile, or the profile an "@profile" names, and the working folder.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Limited: call.Commands != nil, Cwd: call.Cwd},
		call.Argument))
}
