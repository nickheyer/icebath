package security

import (
	"context"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/security"
)

// What makes the bot of a profile unsafe as it is set up: messages of other bots, of this icebath and of every peer, that drive it to run
// commands nobody approves, and a loop guard turned off
type checks struct {
	bots *roster.Roster
}

func Register(registry *security.Registry, bots *roster.Roster) {
	registry.Register(checks{bots: bots})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "bots.unguarded", Title: "Who can drive the bot", Run: c.unguarded},
		{Name: "bots.loops", Title: "Bots messaging back and forth", Run: c.loops},
	}
}

// A bot whose commands run without approval, as any other bot and any peer may message it
func (c checks) unguarded(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	bot, ok := c.bots.Here(cfg.Profile())
	if !ok || cfg.GetString(approvalsconfig.Mode) != approvalsconfig.Off {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Other bots can have @" + bot.Handle + " run commands nobody approves",
		About: "The profile is a bot, so every other bot of this icebath and every icebath that holds a key of it may message it, and " +
			"its approvals are off, so what such a message asks it to run runs at once.",
		Fix: "Turn approvals back on for the profile in /settings, or take it off the roster with /bots remove " + bot.Handle + "."}}, nil
}

// A bot whose loop guard is off, so bots can keep it answering one another without end
func (c checks) loops(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	bot, ok := c.bots.Here(cfg.Profile())
	if !ok || cfg.GetBool(botsconfig.LoopGuard) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "The loop guard of @" + bot.Handle + " is off",
		About: "Bots that keep answering each other can keep it busy, and spend its model's credit, without end.",
		Fix:   "Turn on Loop guard under Bots in /settings.", Repairs: "Turns on the loop guard of the profile.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(botsconfig.LoopGuard, true); err != nil {
				return "", err
			}
			return "The loop guard of @" + bot.Handle + " is on.", nil
		}}}, nil
}
