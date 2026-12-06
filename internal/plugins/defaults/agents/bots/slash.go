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
		{Name: "bots", Usage: "[help|list|show|messages|message|send|stop|resend|add|title|remove|chat|fresh|unpause ...]",
			Help: "The profiles that are bots, and the messages they send each other", Run: c.bots},
	}
}

// Runs the words after /bots as the profile of the session they were typed in, as words typed in a session: a person a chat app limits to
// some of its commands runs only the words that read. Words not understood answer with what they take, which the session shows as it is
// rather than
// under the mark of a refusal
func (c commands) bots(ctx context.Context, call *slash.Call) (string, error) {
	said, _, err := c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID, Limited: call.Commands != nil,
		Chat: true}, call.Argument)
	return said, err
}
