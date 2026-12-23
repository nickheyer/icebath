package bots

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
)

// asking tells the relay which human prompts each session's running reply waits on, so bots that message it hear that it waits on its
// user rather than a silent timeout.
type asking struct {
	relay *relay.Relay
}

func registerHooks(registry *hooks.Registry, messages *relay.Relay) {
	registry.Register(asking{relay: messages})
}

func (a asking) Hooks(*config.Config) []hooks.Hook {
	return []hooks.Hook{
		{Point: hooks.HumanInputRequest, Name: "bots.asked", Owner: "bots", Run: func(_ context.Context, event hooks.Event) (*hooks.Result, error) {
			if asked, ok := event.(hooks.HumanInput); ok {
				a.relay.Asked(asked.Session, asked.ID, asked.Kind)
			}
			return nil, nil
		}},
		{Point: hooks.HumanInputResolved, Name: "bots.answered", Owner: "bots", Run: func(_ context.Context, event hooks.Event) (*hooks.Result,
			error) {
			if answered, ok := event.(hooks.HumanAnswered); ok {
				a.relay.Answered(answered.Session, answered.ID)
			}
			return nil, nil
		}},
	}
}
