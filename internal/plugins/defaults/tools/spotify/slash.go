package spotify

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/server"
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
		{Name: server.Command, UiAction: slash.OpenView(server.Command), Usage: "[status|playing|play|pause|next|previous|volume|shuffle|repeat|devices|queue|search|signin ...]",
			Help: "See and control what plays on your Spotify account", Run: c.spotify},
	}
}

// Executes /spotify commands for the active profile, restricting limited chat callers to read-only actions
func (c commands) spotify(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Limited: call.Commands != nil, Call: call},
		call.Argument))
}
