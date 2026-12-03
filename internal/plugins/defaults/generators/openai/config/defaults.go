package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

func Register(cfg *config.Config, providers *provider.Registry) {
	// The providers offered are those of the profile whose settings are read
	endpoints := func(values *config.Config) []config.Option {
		return append([]config.Option{{Value: "", Title: "OpenAI"}}, providers.Options(values)()...)
	}
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "OpenAI",
		About:  "Images and edits from OpenAI, with an OpenAI account",
		Order:  10,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "The OpenAI model or quality tier that makes images.", Help: "Any OpenAI model ID works too.",
				Default: DefaultModel, Env: []string{"OPENAI_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Name)},
			{Key: Provider, Title: "Provider", About: "Which provider image requests go to.", Default: "", OptionsOf: endpoints, Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    CodexKey,
		Parent: generationconfig.ImageKey,
		Title:  "OpenAI via ChatGPT",
		About:  "Images from OpenAI with your ChatGPT sign-in, no API key",
		Order:  20,
		Settings: []config.Setting{
			{Key: CodexModel, Title: "Model", About: "The quality tier of images made with your ChatGPT sign-in.", Default: DefaultModel,
				Env: []string{"OPENAI_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Codex)},
		},
	}})
}
