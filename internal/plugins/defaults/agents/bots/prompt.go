package bots

import (
	"context"

	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

// sections injects the teammate roster and messaging rules into a bot's active Bot Session prompt.
type sections struct {
	bots  *roster.Roster
	relay *relay.Relay
}

func registerPrompt(registry *prompt.Registry, bots *roster.Roster, messages *relay.Relay) {
	registry.Register(sections{bots: bots, relay: messages})
}

// Placed in the Kept prompt tier because teammate rules only change when the roster updates.
func (s sections) Sections(ctx context.Context, env *prompt.Env) ([]prompt.Section, error) {
	if env.Config == nil || !env.Config.GetBool(botsconfig.Chat) {
		return nil, nil
	}
	// Restrict teammate rules to the active Bot Session, excluding cloned or archived sessions that still have the Chat flag.
	if chat, err := s.relay.Chat(ctx, env.Config.Profile(), false); err == nil && (chat == nil || chat.GetId() != env.SessionID) {
		return nil, nil
	}
	rules := s.bots.Rules(ctx, env.Config)
	if rules == "" {
		return nil, nil
	}
	return []prompt.Section{{Tier: prompt.Kept, Name: "teammates", Text: rules}}, nil
}
