package slash

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	peersserver "github.com/nickheyer/icebath/v2/internal/peers/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

type commands struct {
	verbs *peersserver.Verbs
}

func Register(registry *slash.Slash, verbs *peersserver.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "peers", Usage: "[help|list|add|set|remove|check|run|status|stop ...]",
			Help: "Other icebaths this profile reaches, and runs there", Run: c.peers},
	}
}

// Runs the words after /peers for the profile of the session they were typed in, as words typed in a session: a key is not taken there,
// and a person a chat app limits to some of its commands runs only the words that read
func (c commands) peers(ctx context.Context, call *slash.Call) (string, error) {
	said, _, err := c.verbs.Run(ctx, peersserver.From{Config: call.Config, Limited: call.Commands != nil, Chat: true}, call.Argument)
	return said, err
}
