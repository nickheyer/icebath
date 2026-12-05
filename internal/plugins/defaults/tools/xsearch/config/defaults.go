package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/xai/hosted"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/web"
)

// Register registers the X search settings. chooser lists the reasoning efforts that a search's model accepts.
func Register(cfg *config.Config, chooser hosted.Chooser) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "X search",
		About:  "Search public posts on X with your xAI account",
		Order:  120,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "Model for X searches.",
				Help: "Leave empty to use the first model your xAI account lists that runs X search.", Default: "", Empty: true,
				Picks: providerconfig.ModelOf("xai", web.XAIOAuth)},
			{Key: ReasoningEffort, Title: "Effort", About: "Reasoning effort for X searches.",
				Help: "Leave empty to use the model default. Sent only to a model that accepts it.", Default: "", Empty: true,
				NamesOf: func(values *config.Config) []config.Option { return chooser.Efforts(values, values.GetString(Model)) }},
			{Key: Retries, Title: "Retries", About: "Maximum retries for failed searches.", Default: 2, Counts: "retries", Least: config.Num(0),
				Advanced: true},
			{Key: TimeoutSeconds, Title: "Timeout", About: "Maximum time for a search.", Default: 3 * time.Minute, Min: config.Bound(30 * time.Second),
				Advanced: true},
		},
	}})
}
