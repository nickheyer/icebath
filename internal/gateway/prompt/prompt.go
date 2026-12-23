package prompt

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

type section struct {
	gateway *gateway.Gateway
}

func Register(host *prompt.Prompt, g *gateway.Gateway) {
	host.Register(section{gateway: g})
}

// Sections tells the agent, in a session linked to a chat, which chat it is in, who it talks to and which chat apps are connected.
// The text is kept for the session once there is one: it sits in the part of the prompt that is cached, and a chat app that connects
// or a chat that is renamed halfway must not rewrite it.
func (s section) Sections(ctx context.Context, env *prompt.Env) ([]prompt.Section, error) {
	if env.Config == nil || env.SessionID == "" {
		return nil, nil
	}
	// Only a text is kept: a session that runs before its chat is known gets the section once the chat is.
	described := s.gateway.Described(ctx, env.Config, env.SessionID)
	if described == "" {
		return nil, nil
	}
	text := env.Kept("current chat", func() string { return described })
	return []prompt.Section{{Tier: prompt.Kept, Name: "current chat", Text: text}}, nil
}
