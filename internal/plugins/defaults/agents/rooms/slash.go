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
		{Name: "rooms", Usage: "[help|list|show|log|new|send|stop|continue|retry|discard|approve|deny|rename|disband|peers|share|unshare|" +
			"replica|promote|work ...]",
			Help: "Rooms where several profiles answer you together", Run: c.rooms},
	}
}

// Runs the words after /rooms as the profile of the session they were typed in, as words typed in a session: a person a chat app limits to
// some of its commands runs only the words that read. Words not understood answer with what they take, which the session shows as it is
// rather than
// under the mark of a refusal
func (c commands) rooms(ctx context.Context, call *slash.Call) (string, error) {
	said, _, err := c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID, Limited: call.Commands != nil,
		Chat: true}, call.Argument)
	return said, err
}
