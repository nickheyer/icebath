package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
)

// Register adds FAL image and video settings, listing upscale model choices for a media kind ("image" or "video") through upscalers.
func Register(cfg *config.Config, upscalers func(values *config.Config, kind string) []config.Option) {
	upscalersOf := func(kind string) func(values *config.Config) []config.Option {
		return func(values *config.Config) []config.Option { return upscalers(values, kind) }
	}
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "FAL",
		About:  "Image generation through FAL",
		Order:  30,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "FAL API key for image and video generation.", Help: "Get a key at " + KeyLink + ".",
				Default: "", Env: []string{"FAL_KEY"}, Secret: true},
			{Key: Model, Title: "Model", About: "FAL image model.", Help: "Leave blank for the first text-to-image model FAL lists.",
				Default: "", Picks: generationconfig.ImageModelOf(Name)},
			{Key: UpscaleModel, Title: "Upscale model", About: "FAL model that upscales images.",
				Help: "Leave blank for the first upscaler FAL lists that takes a factor.", Default: "", NamesOf: upscalersOf("image"), Advanced: true},
			{Key: KeyID, Title: "Key ID", About: "ID for a FAL key stored as separate ID and secret values.", Help: "Used with Key secret if API key is blank.",
				Default: "", Env: []string{"FAL_KEY_ID"}, Advanced: true},
			{Key: KeySecret, Title: "Key secret", About: "FAL key secret paired with Key ID.", Default: "", Env: []string{"FAL_KEY_SECRET"}, Secret: true,
				Advanced: true},
			{Key: RunHost, Title: "Host", About: "Base host for FAL requests, sent to queue.<host>.",
				Help:    "A full URL such as http://localhost:8080 is used as written, for a FAL queue-compatible proxy.",
				Default: QueueRun, Env: []string{"FAL_RUN_HOST"}, Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    VideoKey,
		Parent: generationconfig.VideoKey,
		Title:  "FAL",
		About:  "Video generation through FAL",
		Order:  10,
		Settings: []config.Setting{
			{Key: VideoModel, Title: "Model", About: "FAL video model.", Help: "Leave blank for the first text-to-video model FAL lists.",
				Default: "", Env: []string{"FAL_VIDEO_MODEL"}, Picks: generationconfig.VideoModelOf(Name)},
			{Key: VideoUpscaleModel, Title: "Upscale model", About: "FAL model that upscales videos.",
				Help: "Leave blank for the first video upscaler FAL lists that takes a factor.", Default: "", NamesOf: upscalersOf("video"), Advanced: true},
		},
	}})
	cfg.Register(config.Credentials{
		Variables: []config.CredentialVariable{
			{Name: "FAL_KEY", Title: "FAL"},
			{Name: "FAL_KEY_ID", Title: "FAL key ID"},
			{Name: "FAL_KEY_SECRET", Title: "FAL key secret"},
		},
		Shapes: []config.CredentialShape{{Pattern: `fal_[A-Za-z0-9_-]{10,}`}},
	})
}
