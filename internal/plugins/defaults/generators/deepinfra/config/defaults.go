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
		About:  "Open image models hosted by DeepInfra, with a DeepInfra account",
		Order:  70,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "The DeepInfra model that makes images.", Help: "Empty takes the first model DeepInfra lists.",
				Default: "", Empty: true, Env: []string{"DEEPINFRA_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Name)},
			{Key: BaseURL, Title: "Address", About: "The address DeepInfra image requests go to.", Help: "Empty takes the DeepInfra provider's address.",
				Default: "", Empty: true, Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    VideoKey,
		Parent: generationconfig.VideoKey,
		Title:  "DeepInfra",
		About:  "Open video models hosted by DeepInfra, with a DeepInfra account",
		Order:  40,
		Settings: []config.Setting{
			{Key: VideoModel, Title: "Model", About: "The DeepInfra model that makes videos.", Help: "Empty takes the first model DeepInfra lists.",
				Default: "", Empty: true, Picks: generationconfig.VideoModelOf(Name)},
		},
	}})
}
