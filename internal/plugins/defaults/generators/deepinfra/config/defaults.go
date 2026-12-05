package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "DeepInfra",
		About:  "Image generation through your DeepInfra account",
		Order:  70,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "DeepInfra image model.", Help: "Leave empty to use the first model that DeepInfra lists.",
				Default: "", Empty: true, Env: []string{"DEEPINFRA_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Name)},
			{Key: BaseURL, Title: "Address", About: "URL for DeepInfra image requests.", Help: "Leave empty to use the DeepInfra provider URL.",
				Default: "", Empty: true, Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    VideoKey,
		Parent: generationconfig.VideoKey,
		Title:  "DeepInfra",
		About:  "Video generation through your DeepInfra account",
		Order:  40,
		Settings: []config.Setting{
			{Key: VideoModel, Title: "Model", About: "DeepInfra video model.", Help: "Leave empty to use the first model that DeepInfra lists.",
				Default: "", Empty: true, Picks: generationconfig.VideoModelOf(Name)},
		},
	}})
}
