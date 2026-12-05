package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Register adds both services' settings. qualities lists the image qualities that a service's refusals taught for the model its settings
// choose, which the quality settings offer.
func Register(cfg *config.Config, providers *provider.Registry, qualities func(values *config.Config, service string) []config.Option) {
	// The offered providers are the providers in the profile with the settings being read
	endpoints := func(values *config.Config) []config.Option { return providers.Options(values)() }
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "OpenAI",
		About:  "Image generation and editing through OpenAI",
		Order:  10,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "OpenAI image model.", Help: "Leave empty to use the first image model that OpenAI lists.",
				Default: "", Empty: true, Env: []string{"OPENAI_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Name)},
			{Key: Quality, Title: "Quality", About: "Image quality to request.", Help: "Leave empty to use the model's default quality.",
				Default: "", Empty: true, NamesOf: func(values *config.Config) []config.Option { return qualities(values, Name) }},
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
			{Key: CodexModel, Title: "Model", About: "Image model for ChatGPT generation.",
				Help: "Leave empty to use the model that the ChatGPT images endpoint chooses.", Default: "", Empty: true,
				Picks: generationconfig.ImageModelOf(Codex)},
			{Key: CodexQuality, Title: "Quality", About: "Image quality to request.", Help: "Leave empty to use the model's default quality.",
				Default: "", Empty: true, NamesOf: func(values *config.Config) []config.Option { return qualities(values, Codex) }},
		},
	}})
}
