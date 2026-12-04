package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Registers the settings of the model list; picks names the kind of thing a provider is to the pickers of the app
func Register(cfg *config.Config, picks string) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Model list",
		About: "Model catalogs, capabilities, and limits",
		Group: config.GroupModels,
		Order: 40,
		Settings: []config.Setting{
			{Key: Overrides, Title: "Model overrides", About: "Override model limits and capabilities by provider.",
				Help: "Set context size, tool use, vision, reasoning, and model family for individual models or all models from a provider.", Default: map[string]any{}, Custom: true, Picks: picks,
				Entry: &config.Entry{Noun: "provider", Name: "Provider"}},
			{Key: KeptFor, Title: "Cache duration", About: "How long to cache model lists before refreshing.",
				Default: DefaultKeptFor * time.Minute, Unit: time.Minute, Min: config.Bound(time.Minute)},
			{Key: DevEnabled, Title: "Fetch details", About: "Fetch model limits and prices from models.dev when a model list opens.",
				Default: true},
			{Key: DevURL, Title: "Details address", About: "URL for model limits and pricing.",
				Default: DefaultDevURL, Starts: []string{"http://", "https://"}, Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    CatalogKey,
		Parent: Key,
		Title:  "Online catalog",
		About:  "Online catalog used by model pickers",
		Order:  10,
		Settings: []config.Setting{
			{Key: CatalogEnabled, Title: "Fetch online", About: "Fetch the online catalog when opening a model picker.",
				Help: "Disable to use the cached or bundled catalog.", Default: true},
			{Key: CatalogURL, Title: "Catalog URL", About: "Online model catalog URL.", Default: DefaultCatalogURL,
				Starts: []string{"http://", "https://"}, Advanced: true},
			{Key: CatalogProviders, Title: "Provider catalogs", About: "Catalog overrides for specific provider types.",
				Default: map[string]any{}, Advanced: true, Custom: true, Entry: &config.Entry{Noun: "provider type", Name: "Provider type",
					Fields: []config.Setting{{Key: "url", Title: "Catalog URL", About: "Model catalog URL for this provider type.",
						Default: "", Starts: []string{"http://", "https://"}}}}},
		},
	}})
}

// Registers the settings of what a model picked goes through before it takes effect; model names the kind of thing a model is to the
// pickers of the app
func Guards(cfg *config.Config, model string) {
	cfg.Register(config.Sections{{
		Key:    GuardsKey,
		Parent: Key,
		Title:  "Model safeguards",
		About:  "Confirmations for model selection",
		Order:  20,
		Settings: []config.Setting{
			{Key: GuardExpensive, Title: "Cost confirmation", About: "Ask before using a model above the price limits below.",
				Help: "Uses prices reported by the provider or models.dev.", Default: true},
			{Key: GuardInput, Title: "Input price limit", About: "Input price per million tokens, in dollars, that triggers confirmation.",
				Default: DefaultInputLimit, Counts: "dollars", Least: config.Num(0), Advanced: true},
			{Key: GuardOutput, Title: "Output price limit", About: "Output price per million tokens, in dollars, that triggers confirmation.",
				Default: DefaultOutputLimit, Counts: "dollars", Least: config.Num(0), Advanced: true},
			{Key: GuardTraining, Title: "Training data policy", About: "How to handle model tiers that may use your data for training.",
				Help: "These tiers offer lower prices in exchange for using prompts and replies as training data.", Default: TrainingAsk,
				Options: config.Options(
					config.Option{Value: TrainingAsk, Title: "Ask first", About: "Confirm each selection before use"},
					config.Option{Value: TrainingRefuse, Title: "Block", About: "Block these tiers wherever selected"},
					config.Option{Value: TrainingAllow, Title: "Allow", About: "Allow without confirmation, including unattended runs"},
				)},
			{Key: GuardTrainingUnattended, Title: "Unattended training tiers", About: "Allow unattended runs to use training-data tiers without confirmation.",
				Help: "Otherwise, unattended runs stop because confirmation is unavailable.", Default: false, Advanced: true},
			{Key: GuardSwitch, Title: "Model switch threshold", About: "Ask before switching models when a session reaches this token count.",
				Help:    "Switching models requires processing the full session again because provider caches are model-specific.",
				Default: DefaultSwitch, Counts: "tokens", Empty: true, Least: config.Num(1)},
			{Key: GuardAccepted, Title: "Approved models", About: "Models allowed without further confirmation.",
				Help: "Models appear here when you choose to stop asking about them.", Default: []string{}, Picks: model,
				Entry: &config.Entry{Noun: "model"}, Advanced: true},
		},
	}})
}
