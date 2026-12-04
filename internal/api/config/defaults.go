package config

import (
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "API",
		About: "HTTP access for other applications",
		Group: config.GroupApp,
		Order: 41,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Enabled", About: "Expose this profile through an OpenAI-compatible API.",
				Help: "Use the server URL and the key in " + serverconfig.APIKeyVariable +
					" in the profile's .env.", Default: true},
			{Key: ModelName, Title: "Model name", About: "Agent name shown in the API model list.",
				Help: "Clients select the agent by this name. Leave empty to use the profile name, or " + DefaultModelName +
					" for the first profile.", Default: "", Empty: true},
			{Key: ModelRoutes, Title: "Model aliases", About: "Additional model names mapped to specific providers and models.",
				Help:    "Requests using an alias use its provider, model, and settings.",
				Default: map[string]any{}, Empty: true, Entry: &config.Entry{Noun: "name", Name: "Name", Fields: []config.Setting{
					{Key: RouteProvider, Title: "Provider", About: "Provider for this alias.",
						Help: "Leave empty to use the session's provider.", Default: "", Empty: true, Picks: providerconfig.PickProvider},
					{Key: RouteModel, Title: "Model", About: "Model for this alias.",
						Help: "Leave empty to use the session's model.", Default: "", Empty: true, Picks: providerconfig.PickModel},
					{Key: RouteEffort, Title: "Reasoning effort", About: "Reasoning effort for this alias.",
						Help: "Leave empty to use the session's reasoning effort.", Default: "", Empty: true, Options: provider.EffortChoices,
						Picks: auxiliaryconfig.PickEffort},
					{Key: RouteSpeed, Title: "Speed", About: "Service tier for this alias.",
						Help:    "Faster tiers are model-dependent and cost more. Leave empty to use the session's speed.",
						Default: "", Empty: true,
						Options: config.Options(
							config.Option{Value: "normal", Title: "Normal", About: "Standard service tier"},
							config.Option{Value: "fast", Title: "Fast", About: "Faster tier, where supported"},
							config.Option{Value: "ultrafast", Title: "Ultrafast", About: "Fastest tier, where supported"},
						)},
				}}},
			{Key: DirectModels, Title: "Any model", About: "Allow clients to request any model from your providers.",
				Help: "Clients can use a model name or provider/model.", Default: false},
			{Key: ToolProgress, Title: "Tool progress", About: "Include tool progress in streamed replies.",
				Help: "Send tool start and completion events alongside reply text.", Default: true},
			{Key: MaxRuns, Title: "Concurrent requests", About: "Maximum simultaneous requests for this profile.",
				Help: "Additional requests are rejected with a retry response.", Default: 10, Empty: true,
				Counts: "requests", Least: config.Num(1)},
			{Key: CORSOrigins, Title: "Allowed origins", About: "Web origins allowed to call the API from a browser.",
				Help:    "Enter website origins. Use * to allow any origin.",
				Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "website"}, Advanced: true},
			{Key: ToolOutputLimit, Title: "Tool result length", About: "Maximum characters per tool result in a response.",
				Help: "Longer results are truncated with a note about the omitted content.", Default: 20000, Empty: true, Counts: "characters",
				Least: config.Num(1), Advanced: true},
			{Key: StoredResponses, Title: "Stored responses", About: "Maximum responses to retain for follow-up requests.",
				Help: "Discards the oldest responses when the limit is reached.", Default: 100, Counts: "answers", Least: config.Num(1), Advanced: true},
		},
	}})
}
