package rooms

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/server"
	coreserver "github.com/lotekrelay/icebath/v2/internal/server"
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
		{Name: "rooms", UiAction: slash.OpenView("rooms"), Usage: server.Usage, Help: "Rooms where several profiles answer you together",
			// Answering a room member's approval prompt is held as RoomsService.Approve holds it. The verb layer holds the same answer
			// sent through RoomsService.Command.
			Who: []slash.Who{{Verbs: []string{"approve", "deny"}, Grant: coreserver.CanApprove,
				Because: "answers a room member's approval prompt"}},
			Run: c.rooms},
	}
}

// rooms runs a /rooms verb for the session's profile. A chat sender the chat app keeps to some commands runs only the verbs that read.
func (c commands) rooms(ctx context.Context, call *slash.Call) (string, error) {
	said, _, err := c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID, Limited: call.Commands != nil,
		Chat: true}, call.Argument)
	return said, err
}
