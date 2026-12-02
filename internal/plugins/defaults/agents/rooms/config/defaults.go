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
		About:  "How several agents talk together in one room",
		Group:  config.GroupSessions,
		Order:  55,
		Settings: []config.Setting{
			{Key: MaxRounds, Title: "Rounds", About: "Most rounds of replies the members take after one of your messages.",
				Help:    "After the last round the discussion pauses, and Continue in the room gives it as many again, five times at most.",
				Default: 3, Counts: "rounds", Least: config.Num(1), Most: config.Num(most), Advanced: true},
			{Key: MaxMessages, Title: "Replies", About: "Most replies the members post after one of your messages.",
				Help: "After the last reply the discussion pauses, and Continue in the room gives it as many again.", Default: 10,
				Counts: "replies", Least: config.Num(1), Most: config.Num(most), Advanced: true},
			{Key: Profiles, Title: "Allowed profiles", About: "Profiles a new room may seat as members.",
				Help: "A room made before keeps the members it has.", Default: []string{}, Zero: "Any profile", Options: profiles(cfg)},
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
