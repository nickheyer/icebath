package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "Krea",
		About:  "Image generation and editing through Krea",
		Order:  60,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Krea API key.", Help: "Get a key at " + KeyLink + ".", Default: "", Env: []string{"KREA_API_KEY"}, Secret: true},
			{Key: Model, Title: "Model", About: "Krea image model.", Default: DefaultModel, Env: []string{"KREA_IMAGE_MODEL"},
				Picks: generationconfig.ImageModelOf(Name)},
			{Key: Creativity, Title: "Creativity", About: "How closely Krea 2 follows the image prompt.", Default: "medium",
				Options: config.Options(
					config.Option{Value: "raw", Title: "Raw", About: "Use the prompt as written"},
					config.Option{Value: "low", Title: "Low", About: "Stay close to the prompt"},
					config.Option{Value: "medium", Title: "Medium", About: "Allow some interpretation"},
					config.Option{Value: "high", Title: "High", About: "Allow the most interpretation"},
				)},
			{Key: Upscale, Title: "Upscale", About: "Default upscaling behavior for generated images.", Default: "false",
				Options: config.Options(
					config.Option{Value: "true", Title: "On", About: "Upscale unless the agent disables it"},
					config.Option{Value: "false", Title: "Off", About: "Upscale only when requested by the agent"},
				)},
		},
	}})
}
