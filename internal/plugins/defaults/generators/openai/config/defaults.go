package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

func Register(cfg *config.Config, providers *provider.Registry) {
	// The providers offered are those of the profile whose settings are read
	endpoints := func(values *config.Config) []config.Option {
		return append([]config.Option{{Value: "", Title: "OpenAI", About: "Your OpenAI account in Providers, or OPENAI_BASE_URL when it is set"}},
			providers.Options(values)()...)
	}
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "OpenAI",
		About:  "Images and edits from OpenAI, with an OpenAI account",
		Order:  10,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "The OpenAI model or quality tier that makes images.", Help: "Any OpenAI model ID works too.", Default: "",
				Zero: "GPT Image 2 Medium", Env: []string{"OPENAI_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Name)},
			{Key: Provider, Title: "Provider", About: "Which provider's address and API key image requests use.", Default: "", OptionsOf: endpoints,
				Advanced: true},
			{Key: BaseURL, Title: "Address", About: "The address image requests go to.", Help: "This wins over Provider.", Default: "",
				Zero: "The provider's address", Advanced: true},
			{Key: KeyEnv, Title: "Variable", About: "The environment variable that holds the API key.", Default: "", Zero: "The provider's key",
				Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    CodexKey,
		Parent: generationconfig.ImageKey,
		Title:  "OpenAI via ChatGPT",
		About:  "Images from OpenAI with your ChatGPT sign-in, no API key",
		Order:  20,
		Settings: []config.Setting{
			{Key: CodexModel, Title: "Model", About: "The quality tier of images made with your ChatGPT sign-in.", Default: "", Zero: "GPT Image 2 Medium",
				Env: []string{"OPENAI_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Codex)},
		},
	}})
}
