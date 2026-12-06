package spotify

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/server"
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
		{Name: server.Command, Usage: "[status|playing|play|pause|next|previous|volume|shuffle|repeat|devices|queue|search|signin ...]",
			Help: "See and control what plays on your Spotify account", Run: c.spotify},
	}
}

// Runs the words after /spotify on the Spotify account of the session's profile: a person a chat app limits to some of its commands only
// reads, everyone else controls playback and signs in and out. A usage error is the answer itself
func (c commands) spotify(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Limited: call.Commands != nil}, call.Argument))
}
