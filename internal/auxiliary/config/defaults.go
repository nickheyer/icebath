package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

func Register(cfg *config.Config, tasks config.Registrant) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Helper models",
		About: "Provider and model per background task",
		Group: config.GroupModels,
		Order: 30,
		Settings: []config.Setting{
			{Key: FreeOnly, Title: "Free models only", About: "Use only free OpenRouter models for background tasks.", Default: false},
			{Key: OpenRouterModel, Title: "OpenRouter model", About: "Default OpenRouter model for background tasks.",
				Default: DefaultOpenRouterModel, Picks: providerconfig.ModelOf("openrouter")},
			{Key: TransientRetries, Title: "Retries", About: "Maximum retries for background tasks after temporary network errors.", Default: 2,
				Counts: "retries", Least: config.Num(0), Most: config.Num(6), Advanced: true},
		},
	}})
	cfg.Register(tasks)
}
