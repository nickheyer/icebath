package config

import "github.com/lotekrelay/icebath/v2/internal/config"

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Prompt cache",
		About: "Keeping provider caches warm between messages",
		Group: config.GroupModels,
		Order: 55,
		Settings: []config.Setting{
			{Key: KeepWarm, Title: "Keep cache warm", About: "Refresh a paused chat's cached prompt before the provider drops it.",
				Help: "Each refresh costs less than the cache write it prevents.", Default: true, Advanced: true},
		},
	}})
}
