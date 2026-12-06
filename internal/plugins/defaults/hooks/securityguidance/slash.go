package securityguidance

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/server"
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
		{Name: server.Command, Usage: "[status|on|off|mode|rules|rule|scan ...]", Help: "Warn the agent of dangerous code it writes", Run: c.run},
	}
}

// Runs the words after /security-guidance for the session's profile, paths read from the folder it works in: a person a chat app limits to
// some of its commands only reads. A usage error is the answer itself
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Limited: call.Commands != nil, Cwd: call.Cwd},
		call.Argument))
}
