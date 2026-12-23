package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Register registers model list settings. picks specifies the provider picker kind.
func Register(cfg *config.Config, picks string) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Model list",
		About: "Model listings, capabilities and limits",
		Group: config.GroupModels,
		Order: 40,
		Settings: []config.Setting{
			{Key: Overrides, Title: "Model overrides", About: "Override model limits and capabilities by provider.",
				Help: "Set context size, tool use, vision and reasoning for individual models or all models from a provider.", Default: map[string]any{}, Custom: true, Picks: picks,
				Entry: &config.Entry{Noun: "provider", Name: "Provider"},
				Domain: &config.Domain{
					Domain:  "models",
					Service: "icebath.provider.v1.ProviderService",
					RPCs:    []string{"Limits", "SetLimit", "RemoveLimit"},
					Label:   "Model list",
				}},
			{Key: KeptFor, Title: "Cache duration", About: "How long to cache model lists before refreshing.",
				Default: DefaultKeptFor * time.Minute, Unit: time.Minute, Min: config.Bound(time.Minute)},
			{Key: DevEnabled, Title: "Fetch details", About: "Fetch model limits and prices from models.dev when a model list opens.",
				Default: true},
			{Key: DevURL, Title: "Details address", About: "URL for model limits and pricing.",
				Default: DefaultDevURL, Starts: []string{"http://", "https://"}, Advanced: true},
			{Key: CatalogURL, Title: "Catalog address", About: "URL of a model catalog that orders and describes provider model lists.",
				Help:    "A JSON catalog of recommended models per provider. A provider's own catalog address takes precedence over this one.",
				Default: "", Empty: true, Starts: []string{"http://", "https://"}, Advanced: true},
		},
	}})
}

// Guards registers model guard settings. model specifies the model picker kind.
func Guards(cfg *config.Config, model string) {
	cfg.Register(config.Sections{{
		Key:    GuardsKey,
		Parent: Key,
		Title:  "Model safeguards",
		About:  "When to ask before using a model",
		Order:  20,
		Settings: []config.Setting{
			{Key: GuardExpensive, Title: "Cost confirmation", About: "Ask before using a model above the price limits below.",
				Help: "Uses prices reported by the provider or models.dev.", Default: true},
			{Key: GuardInput, Title: "Input price limit", About: "Input price per million tokens, in dollars, that triggers confirmation.",
				Default: DefaultInputLimit, Counts: "dollars", Least: config.Num(0), Advanced: true},
			{Key: GuardOutput, Title: "Output price limit", About: "Output price per million tokens, in dollars, that triggers confirmation.",
				Default: DefaultOutputLimit, Counts: "dollars", Least: config.Num(0), Advanced: true},
			{Key: GuardDeprecated, Title: "Deprecation confirmation", About: "Ask before using a model marked as deprecated.",
				Help: "Uses the provider's model list or models.dev.", Default: true},
			{Key: GuardTraining, Title: "Training confirmation", About: "Ask before using a model whose vendor may train on what you send.",
				Help: "Uses training notices in the provider's model list.", Default: true},
			{Key: GuardTrainingUnattended, Title: "Unattended training models",
				About: "Let unattended runs use models whose vendor may train on what you send.",
				Help:  "Scheduled and background runs log the warning and continue instead of stopping.", Default: false, Advanced: true},
			{Key: GuardSwitch, Title: "Model switch threshold", About: "Ask before switching models when a session reaches this token count.",
				Help:    "The new model has to process the session again. It can't reuse the previous model's cache.",
				Default: DefaultSwitch, Counts: "tokens", Empty: true, Least: config.Num(1)},
			{Key: GuardAccepted, Title: "Approved models", About: "Models allowed without further confirmation.",
				Help: "Choosing not to be asked again adds the model to this list.", Default: []string{}, Picks: model,
				Entry: &config.Entry{Noun: "model"}, Advanced: true},
		},
	}})
}
