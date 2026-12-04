package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/web"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "X search",
		About:  "Search public posts on X with your xAI account",
		Order:  120,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "Model for X searches.", Help: "Searches run on your xAI account.", Default: DefaultModel,
				Picks: providerconfig.ModelOf("xai", web.XAIOAuth)},
			{Key: ReasoningEffort, Title: "Effort", About: "Reasoning effort for X searches.",
				Help: "Leave empty to use the model default.", Default: "", Empty: true,
				Options: config.Options(
					config.Option{Value: "low", Title: "Low", About: "Fastest replies with minimal reasoning"},
					config.Option{Value: "medium", Title: "Medium", About: "Balance speed and reasoning"},
					config.Option{Value: "high", Title: "High", About: "More reasoning with slower replies"},
					config.Option{Value: "xhigh", Title: "Extra high", About: "Maximum reasoning with the slowest replies"},
				)},
			{Key: Retries, Title: "Retries", About: "Maximum retries for failed searches.", Default: 2, Counts: "retries", Least: config.Num(0),
				Advanced: true},
			{Key: TimeoutSeconds, Title: "Timeout", About: "Maximum time for a search.", Default: 3 * time.Minute, Min: config.Bound(30 * time.Second),
				Advanced: true},
		},
	}})
}
