package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Register adds OpenAI image settings, using qualities to list learned quality options for the active model.
func Register(cfg *config.Config, providers *provider.Registry, qualities func(values *config.Config, service string) []config.Option) {
	// endpoints lists configured providers in the profile.
	endpoints := func(values *config.Config) []config.Option { return providers.Options(values)() }
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "OpenAI",
		About:  "Image generation and editing through OpenAI",
		Order:  10,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "OpenAI image model.", Help: "Leave empty to use OpenAI's default image model.",
				Default: "", Empty: true, Env: []string{"OPENAI_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Name)},
			{Key: Quality, Title: "Quality", About: "Image quality to request.", Help: "Leave empty to use the model's default quality.",
				Default: "", Empty: true, NamesOf: func(values *config.Config) []config.Option { return qualities(values, Name) }},
			{Key: Provider, Title: "Provider", About: "Provider for image requests.", Help: "Leave empty to send image requests to OpenAI.",
				Default: "", Empty: true, OptionsOf: endpoints, Advanced: true},
		},
	}})
}
