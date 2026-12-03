package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

func Register(cfg *config.Config, tasks config.Registrant) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Helper models",
		About: "Models for the side jobs of sessions",
		Group: config.GroupModels,
		Order: 30,
		Settings: []config.Setting{
			{Key: FreeOnly, Title: "Free models only", About: "Use only free OpenRouter models for side jobs.", Default: false},
			{Key: OpenRouterModel, Title: "OpenRouter model", About: "The OpenRouter model that side jobs use when they name none.",
				Default: DefaultOpenRouterModel, Picks: providerconfig.ModelOf("openrouter")},
			{Key: TransientRetries, Title: "Retries", About: "How many times a side job is tried again after a brief network error.", Default: 2,
				Counts: "retries", Least: config.Num(0), Most: config.Num(6), Advanced: true},
		},
	}})
	cfg.Register(tasks)
}
