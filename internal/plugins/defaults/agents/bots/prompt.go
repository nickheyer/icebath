package bots

import (
	"context"

	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/prompt"
)

// The teammate rules of a bot, in the prompt of its Bot Session alone: who its teammates are, how it messages them and how it answers them
type sections struct {
	bots *roster.Roster
}

func registerPrompt(registry *prompt.Registry, bots *roster.Roster) {
	registry.Register(sections{bots: bots})
}

// Kept with the memory and the skills, as the rules change only once the roster does, which builds the prompt of the Bot Session again
func (s sections) Sections(ctx context.Context, env *prompt.Env) ([]prompt.Section, error) {
	if env.Config == nil || !env.Config.GetBool(botsconfig.Chat) {
		return nil, nil
	}
	rules := s.bots.Rules(ctx, env.Config)
	if rules == "" {
		return nil, nil
	}
	return []prompt.Section{{Tier: prompt.Kept, Name: "teammates", Text: rules}}, nil
}
