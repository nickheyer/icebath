package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Other agents",
		About: "Bringing in the setup of another agent program",
		Group: config.GroupApp,
		Order: 46,
		Settings: []config.Setting{
			{Key: Offer, Title: "Offer at first start", About: "Say so when another agent's setup is found as a profile first starts.",
				Help: "Such as Claude Code, Codex or OpenClaw. Bring one in with /migrate whenever you like.", Default: true},
			{Key: Snapshot, Title: "Snapshot first", About: "Take a quick snapshot of every profile before an import changes anything.",
				Help: "An import can also be taken back from the Migrate page or with /migrate undo.", Default: true},
			{Key: Sessions, Title: "Sessions brought in", About: "How many sessions of a program one import brings, the newest first.",
				Help: "A session imported before is never brought in twice.", Default: 200, Counts: "sessions", Zero: "None",
				Least: config.Num(0), Most: config.Num(100000)},
		},
	}})
}
