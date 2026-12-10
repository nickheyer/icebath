package security

import (
	"context"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/security"
)

// Security checks for bot profiles: unapproved command execution from incoming messages and disabled loop guards.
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

// Warns when a bot profile has command approvals disabled, allowing local or peer bots to trigger unapproved commands.
func (c checks) unguarded(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	bot, ok := c.bots.Here(cfg.Profile())
	if !ok || cfg.GetString(approvalsconfig.Mode) != approvalsconfig.Off {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Other bots can make @" + bot.Handle + " run unapproved commands",
		About: "Because this profile is a bot, any local bot or authorized peer can message it, and with approvals off, " +
			"commands requested in those messages run immediately.",
		Fix: "Turn approvals back on for this profile in /settings, or remove it from the roster with /bots remove " + bot.Handle + "."}}, nil
}

// Warns when a bot's loop guard is disabled, allowing unbounded bot-to-bot reply loops.
func (c checks) loops(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	bot, ok := c.bots.Here(cfg.Profile())
	if !ok || cfg.GetBool(botsconfig.LoopGuard) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Loop guard is off for @" + bot.Handle,
		About: "Bots replying back and forth can keep this bot busy and exhaust model credits.",
		Fix:   "Turn on Loop guard under Bots in /settings.", Repairs: "Turns on the profile's loop guard.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(botsconfig.LoopGuard, true); err != nil {
				return "", err
			}
			return "Loop guard is now on for @" + bot.Handle + ".", nil
		}}}, nil
}
