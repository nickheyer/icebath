package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Global: true,
		Title:  "On battery",
		About:  "Pause background work on battery power",
		Group:  config.GroupApp,
		Order:  66,
		Settings: []config.Setting{
			{Key: Waits, Title: "Paused work", About: "Background tasks to pause on battery power.",
				Help: "Manually started work runs immediately.", Empty: true,
				Default: []string{Downloads, Indexing, Upkeep}, Options: func() []config.Option { return Kinds }},
			{Key: Above, Title: "Battery threshold", About: "Allow paused tasks to run above this battery charge.",
				Help: "Below this charge, tasks wait for external power.", Default: 0.0, Empty: true,
				Counts: config.Share, Least: config.Num(0.01), Most: config.Num(1)},
			{Key: Saver, Title: "Respect power saver", About: "Pause these tasks in power-saving mode, even when plugged in.",
				Help: "Supports Windows Battery Saver, macOS Low Power Mode and Linux power-saving profiles.", Default: true},
		},
	}})
}
