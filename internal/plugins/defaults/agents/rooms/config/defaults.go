package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// Upper bound for room round and reply limits
const most = 50_000

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Rooms",
		About:  "Group discussions across multiple agents",
		Group:  config.GroupSessions,
		Order:  55,
		Settings: []config.Setting{
			{Key: MaxRounds, Title: "Round limit", About: "Maximum discussion rounds after each user message.",
				Help:    "Discussion pauses at the limit. /rooms continue allows another batch of rounds, up to five times.",
				Default: 3, Counts: "rounds", Least: config.Num(1), Most: config.Num(most), Advanced: true},
			{Key: MaxMessages, Title: "Reply limit", About: "Maximum member replies after each user message.",
				Help: "Discussion pauses at the limit. /rooms continue allows another batch of replies.", Default: 10,
				Counts: "replies", Least: config.Num(1), Most: config.Num(most), Advanced: true},
			{Key: Profiles, Title: "Allowed profiles", About: "Profiles available as members of new rooms.",
				Help: "Existing rooms keep their current members.", Default: []string{}, Empty: true, Options: profiles(cfg)},
		},
	}})
}

// Returns selectable profile options, or nil if profiles cannot be listed.
func profiles(cfg *config.Config) func() []config.Option {
	return func() []config.Option {
		names, err := profile.Names(cfg)
		if err != nil {
			return nil
		}
		out := make([]config.Option, 0, len(names))
		for _, name := range names {
			out = append(out, config.Option{Value: name, Title: name})
		}
		return out
	}
}
