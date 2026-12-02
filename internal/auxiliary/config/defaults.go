package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

func Register(cfg *config.Config, tasks config.Registrant) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Helper models",
		About: "Models for side jobs such as naming sessions",
		Group: config.GroupModels,
		Order: 30,
		Settings: []config.Setting{
			{Key: FreeOnly, Title: "Free models only", About: "Use only free OpenRouter models for side jobs.", Default: false},
			{Key: OpenRouterModel, Title: "OpenRouter model", About: "The OpenRouter model that side jobs use when they name none.", Default: "",
				Zero: "Built-in free model", Picks: providerconfig.ModelOf("openrouter")},
			{Key: TransientRetries, Title: "Retries", About: "How many times a side job is tried again after a brief network error.", Default: 2,
				Counts: "retries", Least: config.Num(0), Most: config.Num(6), Advanced: true},
		},
	}})
	cfg.Register(tasks)
}

// Normal speed among the choices of a Speed setting, kept as its word where a setting left empty takes the speed of something else
var NormalSpeed = config.Option{Value: "normal", Title: "Normal", About: "The provider's usual speed and price"}

// Choices of a Speed setting, the tier the provider serves the work at: those given, normal speed or what the setting left empty takes,
// then slow, fast and ultrafast
func Speeds(first ...config.Option) func() []config.Option {
	return config.Options(slices.Concat(first, []config.Option{
		{Value: "slow", Title: "Slow", About: "Cheaper and slower, for a job that can wait"},
		{Value: "fast", Title: "Fast", About: "Priority processing, or the fast mode, where the model has it"},
		{Value: "ultrafast", Title: "Ultrafast", About: "OpenAI's fastest tier, for the models that have it"},
	})...)
}
