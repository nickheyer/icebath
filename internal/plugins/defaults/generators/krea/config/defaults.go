package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
)

// Register adds Krea image and video settings, listing enhancer choices for a media kind ("image" or "video") through enhancers.
func Register(cfg *config.Config, enhancers func(values *config.Config, kind string) []config.Option) {
	enhancersOf := func(kind string) func(values *config.Config) []config.Option {
		return func(values *config.Config) []config.Option { return enhancers(values, kind) }
	}
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "Krea",
		About:  "Image generation and editing through Krea",
		Order:  60,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your Krea API key.", Help: "Get a key at " + KeyLink + ".", Default: "", Env: []string{"KREA_API_KEY"}, Secret: true},
			{Key: Host, Title: "API address", About: "Address that receives Krea generation requests.",
				Help:    "Keep Krea's own address, or enter a Krea-compatible proxy such as http://localhost:8080. Models are still listed from Krea.",
				Default: BaseURL, Advanced: true},
			{Key: Model, Title: "Model", About: "Krea image model.", Help: "Leave blank for the first image model Krea lists.", Default: "",
				Env: []string{"KREA_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Name)},
			{Key: Upscale, Title: "Upscale", About: "Default upscaling behavior for generated images.", Default: "false",
				Options: config.Options(
					config.Option{Value: "true", Title: "On", About: "Upscale unless the agent disables it"},
					config.Option{Value: "false", Title: "Off", About: "Upscale only when requested by the agent"},
				)},
			{Key: UpscaleModel, Title: "Upscale model", About: "Krea model that enhances images.",
				Help: "Leave blank for the first image enhancer Krea lists that takes a factor.", Default: "", NamesOf: enhancersOf("image"), Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    VideoKey,
		Parent: generationconfig.VideoKey,
		Title:  "Krea",
		About:  "Video generation through Krea",
		Order:  60,
		Settings: []config.Setting{
			{Key: VideoModel, Title: "Model", About: "Krea video model.", Help: "Leave blank for the first video model Krea lists.",
				Default: "", Env: []string{"KREA_VIDEO_MODEL"}, Picks: generationconfig.VideoModelOf(Name)},
			{Key: VideoUpscaleModel, Title: "Upscale model", About: "Krea model that enhances videos.",
				Help: "Leave blank for the first video enhancer Krea lists.", Default: "", NamesOf: enhancersOf("video"), Advanced: true},
		},
	}})
	cfg.Register(config.Credentials{Variables: []config.CredentialVariable{{Name: "KREA_API_KEY", Title: "Krea"}}})
}
