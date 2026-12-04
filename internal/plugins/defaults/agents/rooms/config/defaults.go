package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// Most rounds or replies a discussion may be given: a room keeps no more events than this, so no discussion ever takes more
const most = 50_000

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "Rooms",
		About:  "Conversations between multiple agents",
		Group:  config.GroupSessions,
		Order:  55,
		Settings: []config.Setting{
			{Key: MaxRounds, Title: "Round limit", About: "Maximum discussion rounds after each user message.",
				Help:    "Discussion pauses at the limit. Continue allows another batch of rounds, up to five times.",
				Default: 3, Counts: "rounds", Least: config.Num(1), Most: config.Num(most), Advanced: true},
			{Key: MaxMessages, Title: "Reply limit", About: "Maximum member replies after each user message.",
				Help: "Discussion pauses at the limit. Continue allows another batch of replies.", Default: 10,
				Counts: "replies", Least: config.Num(1), Most: config.Num(most), Advanced: true},
			{Key: Profiles, Title: "Allowed profiles", About: "Profiles available as members of new rooms.",
				Help: "Existing rooms keep their current members.", Default: []string{}, Empty: true, Options: profiles(cfg)},
		},
	}})
}

// Values the setting may take that name the profiles of this computer; none where the profiles can't be listed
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
