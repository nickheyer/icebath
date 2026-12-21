package rooms

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/server"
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
		{Name: "rooms", UiAction: slash.OpenView("rooms"), Usage: "[help|list|show|log|new|send|stop|continue|retry|discard|approve|deny|rename|disband|peers|share|unshare|" +
			"replica|promote|work ...]",
			Help: "Rooms where several profiles answer you together", Run: c.rooms},
	}
}

// Executes /rooms subcommands for the active session profile; restricted chat-app callers can run read-only commands.
func (c commands) rooms(ctx context.Context, call *slash.Call) (string, error) {
	said, _, err := c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID, Limited: call.Commands != nil,
		Chat: true}, call.Argument)
	return said, err
}
