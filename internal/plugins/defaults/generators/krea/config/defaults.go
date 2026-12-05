package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
)

// enhancers returns the enhancer names for the kind's upscale model setting.
func enhancers(kind string) func(values *config.Config) []config.Option {
	return func(values *config.Config) []config.Option {
		if Enhancers == nil {
			return nil
		}
		return Enhancers(values, kind)
	}
}

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "Krea",
		About:  "Image generation and editing through Krea",
		Order:  60,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Krea API key.", Help: "Get a key at " + KeyLink + ".", Default: "", Env: []string{"KREA_API_KEY"}, Secret: true},
			{Key: Model, Title: "Model", About: "Krea image model endpoint.", Help: "Leave empty for the first image model Krea lists.", Default: "",
				Env: []string{"KREA_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Name)},
			{Key: Upscale, Title: "Upscale", About: "Default upscaling behavior for generated images.", Default: "false",
				Options: config.Options(
					config.Option{Value: "true", Title: "On", About: "Upscale unless the agent disables it"},
					config.Option{Value: "false", Title: "Off", About: "Upscale only when requested by the agent"},
				)},
			{Key: UpscaleModel, Title: "Upscale model", About: "Krea endpoint that enhances images.",
				Help: "Leave empty for the first image enhancer Krea lists that takes a factor.", Default: "", NamesOf: enhancers("image"), Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    VideoKey,
		Parent: generationconfig.VideoKey,
		Title:  "Krea",
		About:  "Video generation through Krea",
		Order:  60,
		Settings: []config.Setting{
			{Key: VideoModel, Title: "Model", About: "Krea video model endpoint.", Help: "Leave empty for the first video model Krea lists.",
				Default: "", Env: []string{"KREA_VIDEO_MODEL"}, Picks: generationconfig.VideoModelOf(Name)},
			{Key: VideoUpscaleModel, Title: "Upscale model", About: "Krea endpoint that enhances videos.",
				Help: "Leave empty for the first video enhancer Krea lists.", Default: "", NamesOf: enhancers("video"), Advanced: true},
		},
	}})
}
