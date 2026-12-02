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
		About: "How other programs reach the agent over HTTP",
		Group: config.GroupApp,
		Order: 41,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Answer programs", About: "Answer the programs that speak the OpenAI API to this profile.",
				Help: "Programs reach the agent at the address of the server, with the key in " + serverconfig.APIKeyVariable +
					" of the .env of the profile.", Default: true},
			{Key: ModelName, Title: "Model name", About: "The name the agent goes by in the list of models.",
				Help: "Programs pick the agent by this name. With none, the agent goes by the name of the profile, and by " + DefaultModelName +
					" on the first profile.", Default: "", Zero: "Profile name"},
			{Key: ModelRoutes, Title: "Other model names", About: "More names a program can ask for, each answered by a model you pick.",
				Help:    "A request that asks for one of these names is answered by the provider and model set for it.",
				Default: map[string]any{}, Zero: "None", Entry: &config.Entry{Noun: "name", Name: "Name", Fields: []config.Setting{
					{Key: RouteProvider, Title: "Provider", About: "The provider that answers under this name.", Default: "",
						Zero: "As the agent", Picks: providerconfig.PickProvider},
					{Key: RouteModel, Title: "Model", About: "The model that answers under this name.", Default: "", Zero: "As the agent",
						Picks: providerconfig.PickModel},
					{Key: RouteEffort, Title: "Reasoning effort", About: "How hard the model thinks under this name.", Default: "",
						Options: func() []config.Option { return provider.EffortOptions(config.Option{Title: "As the agent"}) },
						Picks:   auxiliaryconfig.PickEffort},
					{Key: RouteSpeed, Title: "Speed", About: "How fast the model answers under this name.",
						Help: "A faster tier costs more, and only some models of some providers have one.", Default: "",
						Options: func() []config.Option {
							return []config.Option{{Value: "", Title: "As the agent", About: "The speed set for the agent"},
								{Value: "normal", Title: "Normal", About: "The usual tier of the provider"},
								{Value: "fast", Title: "Fast", About: "The faster tier, where the model has one"},
								{Value: "ultrafast", Title: "Ultrafast", About: "The fastest tier, where the model has one"}}
						}},
				}}},
			{Key: DirectModels, Title: "Any model", About: "Let a program name any model of your providers as the model that answers.",
				Help: "A request then picks the model by its name, or by provider and model with a slash between them.", Default: false},
			{Key: ToolProgress, Title: "Tool progress", About: "Tell a program what the agent does while a reply streams.",
				Help: "Each tool the agent runs is told as it starts and as it ends, beside the text of the reply.", Default: true},
			{Key: MaxRuns, Title: "Requests at once", About: "The most requests the agent answers for this profile at the same time.",
				Help: "A request past this number is turned away and told to try again shortly.", Default: 10, Zero: "Any number",
				Counts: "requests", Least: config.Num(0)},
			{Key: CORSOrigins, Title: "Websites", About: "The websites whose pages may call the API from a browser.",
				Help:    "Each by where it is served from, such as https://app.example.com. A star lets any website call.",
				Default: []string{}, Zero: "None", Entry: &config.Entry{Noun: "website"}, Advanced: true},
			{Key: ToolOutputLimit, Title: "Tool result length", About: "The most characters told of each tool result in an answer.",
				Help: "A longer result is cut, with a note of how much was left out.", Default: 0, Zero: "All of it", Counts: "characters",
				Least: config.Num(0), Advanced: true},
			{Key: StoredResponses, Title: "Kept answers", About: "How many answers are kept so a later request can go on from one.",
				Help: "The oldest go first once more are kept than this.", Default: 100, Counts: "answers", Least: config.Num(1), Advanced: true},
		},
	}})
}
