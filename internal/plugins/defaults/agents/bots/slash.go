package bots

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/server"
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
		{Name: "bots", UiAction: slash.OpenView("bots"), Usage: "[help|list|show|messages|message|deliveries|send|stop|resend|add|title|remove|chat|fresh|unpause ...]",
			Help: "Manage bot profiles and inter-bot messages", Run: c.bots},
	}
}

// bots executes /bots subcommands against the current profile and session, returning usage text for unrecognized commands.
func (c commands) bots(ctx context.Context, call *slash.Call) (string, error) {
	said, _, err := c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID, Limited: call.Commands != nil,
		Chat: true}, call.Argument)
	return said, err
}
