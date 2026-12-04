package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

func Register(cfg *config.Config, providers *provider.Registry) {
	// The providers offered are those of the profile whose settings are read
	endpoints := func(values *config.Config) []config.Option { return providers.Options(values)() }
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "OpenAI",
		About:  "Image generation and editing through OpenAI",
		Order:  10,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "OpenAI image model or quality tier.", Help: "You can also enter an OpenAI model ID.",
				Default: DefaultModel, Env: []string{"OPENAI_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Name)},
			{Key: Provider, Title: "Provider", About: "Provider for image requests.", Help: "Leave empty to send image requests to OpenAI.",
				Default: "", Empty: true, OptionsOf: endpoints, Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    CodexKey,
		Parent: generationconfig.ImageKey,
		Title:  "OpenAI via ChatGPT",
		About:  "Image generation through your ChatGPT account",
		Order:  20,
		Settings: []config.Setting{
			{Key: CodexModel, Title: "Model", About: "Image quality tier for ChatGPT generation.", Default: DefaultModel,
				Env: []string{"OPENAI_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Codex)},
		},
	}})
}
