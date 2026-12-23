package bots

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/server"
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
		{Name: "bots", UiAction: slash.OpenView("bots"), Usage: server.Usage, Help: "Manage bot profiles and inter-bot messages", Run: c.bots},
	}
}

// bots runs a /bots verb for the session's profile. A connection whose ticket reaches one profile acts only for that profile, as it does
// through BotsService, and a chat sender the chat app keeps to some commands runs only the verbs that read.
func (c commands) bots(ctx context.Context, call *slash.Call) (string, error) {
	said, _, err := c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID, Limited: call.Commands != nil,
		Chat: true, Scoped: slash.LinkOf(ctx).Scoped}, call.Argument)
	return said, err
}
