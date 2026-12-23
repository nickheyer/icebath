package slash

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	peersserver "github.com/lotekrelay/icebath/v2/internal/peers/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

type commands struct {
	verbs *peersserver.Verbs
}

func Register(registry *slash.Slash, verbs *peersserver.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "peers", UiAction: slash.OpenView("peers"), Usage: "[help|list|add|set|remove|check|run|status|stop ...]",
			Help: "Manage remote icebath peers and runs", Run: c.peers},
	}
}

// peers dispatches /peers subcommands with chat-session restrictions enabled.
func (c commands) peers(ctx context.Context, call *slash.Call) (string, error) {
	said, _, err := c.verbs.Run(ctx, peersserver.From{Config: call.Config, Limited: call.Commands != nil, Chat: true}, call.Argument)
	return said, err
}
