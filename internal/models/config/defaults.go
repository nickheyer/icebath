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
		About: "Where the list of models and their limits comes from",
		Group: config.GroupModels,
		Order: 40,
		Settings: []config.Setting{
			{Key: Overrides, Title: "Limits and abilities", About: "Limits and abilities you set for models, listed by provider.",
				Help: "Each model of a provider, or every model of it, may set its context window, whether it uses tools, sees images and " +
					"reasons, and its model family.", Default: map[string]any{}, Custom: true, Picks: picks,
				Entry: &config.Entry{Noun: "provider", Name: "Provider"}},
			{Key: KeptFor, Title: "Keep lists for", About: "How long a fetched model list is used before icebath fetches it again.",
				Default: DefaultKeptFor * time.Minute, Unit: time.Minute, Min: config.Bound(time.Minute)},
			{Key: DevEnabled, Title: "Fetch details", About: "Fetch model limits and prices from models.dev when a model list opens.",
				Default: true},
			{Key: DevURL, Title: "Details address", About: "The address model limits and prices are read from.",
				Default: DefaultDevURL, Starts: []string{"http://", "https://"}, Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    CatalogKey,
		Parent: Key,
		Title:  "Online list",
		About:  "The online list of the models that pickers offer",
		Order:  10,
		Settings: []config.Setting{
			{Key: CatalogEnabled, Title: "Fetch online", About: "Fetch the list of models that pickers offer when a model list is shown.",
				Help: "When off, pickers offer the list icebath ships with, or the last one fetched.", Default: true},
			{Key: CatalogURL, Title: "Fetch address", About: "The address the online list of models is fetched from.", Default: DefaultCatalogURL,
				Starts: []string{"http://", "https://"}, Advanced: true},
			{Key: CatalogProviders, Title: "Provider catalogs", About: "Lists of models for single kinds of provider, used over the main list.",
				Default: map[string]any{}, Advanced: true, Custom: true, Entry: &config.Entry{Noun: "kind of provider", Name: "Kind of provider",
					Fields: []config.Setting{{Key: "url", Title: "List address", About: "The address of the list of models for this kind of provider.",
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
		Title:  "Model guards",
		About:  "What is asked before a model you pick is used",
		Order:  20,
		Settings: []config.Setting{
			{Key: GuardExpensive, Title: "Ask before expensive models", About: "Ask before a model priced past the limits below is used.",
				Help: "Only prices icebath knows count: those the provider lists, or those models.dev keeps for it.", Default: true},
			{Key: GuardInput, Title: "Input price limit", About: "Dollars for a million tokens read, past which a model counts as expensive.",
				Default: DefaultInputLimit, Counts: "dollars", Least: config.Num(0), Advanced: true},
			{Key: GuardOutput, Title: "Output price limit", About: "Dollars for a million tokens written, past which a model counts as expensive.",
				Default: DefaultOutputLimit, Counts: "dollars", Least: config.Num(0), Advanced: true},
			{Key: GuardTraining, Title: "Data-training tiers", About: "What happens when you pick a model whose provider may train on what you send.",
				Help: "Such a tier costs less because its maker trains on your prompts and the answers.", Default: TrainingAsk,
				Options: config.Options(
					config.Option{Value: TrainingAsk, Title: "Ask first", About: "Each pick of such a model is confirmed before it is used"},
					config.Option{Value: TrainingRefuse, Title: "Never use them", About: "Such a model is refused wherever it is picked"},
					config.Option{Value: TrainingAllow, Title: "Use them unasked", About: "Nothing is asked, and runs nobody watches use them too"},
				)},
			{Key: GuardTrainingUnattended, Title: "Unattended on training tiers", About: "Let runs nobody watches use a data-training tier unasked.",
				Help: "Otherwise such a run stops and says why, as nobody is there to confirm the tier.", Default: false, Advanced: true},
			{Key: GuardSwitch, Title: "Large switch warning", About: "Ask before a switch of model once a session holds this many tokens.",
				Help:    "The new model reads the whole session again at its full price, as providers keep their caches for each model.",
				Default: DefaultSwitch, Counts: "tokens", Empty: true, Least: config.Num(1)},
			{Key: GuardAccepted, Title: "Models not asked about", About: "Models you had icebath stop asking about, used without a question.",
				Help: "A model is added here when you answer that icebath should stop asking about it.", Default: []string{}, Picks: model,
				Entry: &config.Entry{Noun: "model"}, Advanced: true},
		},
	}})
}
