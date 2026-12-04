package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Other agents",
		About: "Import settings and sessions from other agents",
		Group: config.GroupApp,
		Order: 46,
		Settings: []config.Setting{
			{Key: Offer, Title: "Import prompt", About: "Offer to import detected agent settings when a profile first starts.",
				Help: "You can also import anytime with /migrate.", Default: false},
			{Key: Snapshot, Title: "Backup before import", About: "Back up all profiles before importing.",
				Help: "Undo an import from the Migrate page or with /migrate undo.", Default: true},
			{Key: Sessions, Title: "Session limit", About: "Maximum sessions to import, newest first.",
				Help: "Previously imported sessions are skipped.", Default: 200, Counts: "sessions",
				Least: config.Num(0), Most: config.Num(100000)},
		},
	}})
}
