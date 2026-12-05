package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
)

// upscalers returns the upscaler names for the kind's upscale model setting.
func upscalers(kind string) func(values *config.Config) []config.Option {
	return func(values *config.Config) []config.Option {
		if Upscalers == nil {
			return nil
		}
		return Upscalers(values, kind)
	}
}

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "FAL",
		About:  "Image generation through FAL",
		Order:  30,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "FAL API key for image and video generation.", Help: "Get a key at " + KeyLink + ".",
				Default: "", Env: []string{"FAL_KEY"}, Secret: true},
			{Key: Model, Title: "Model", About: "FAL image model endpoint.", Help: "Leave empty for the first text-to-image model FAL lists.",
				Default: "", Picks: generationconfig.ImageModelOf(Name)},
			{Key: UpscaleModel, Title: "Upscale model", About: "FAL endpoint that upscales images.",
				Help: "Leave empty for the first upscaler FAL lists that takes a factor.", Default: "", NamesOf: upscalers("image"), Advanced: true},
			{Key: KeyID, Title: "Key ID", About: "ID for a FAL key stored as separate ID and secret values.", Help: "Used with Key secret if API key is empty.",
				Default: "", Env: []string{"FAL_KEY_ID"}, Advanced: true},
			{Key: KeySecret, Title: "Key secret", About: "FAL key secret paired with Key ID.", Default: "", Env: []string{"FAL_KEY_SECRET"}, Secret: true,
				Advanced: true},
			{Key: RunHost, Title: "Host", About: "Base host for FAL requests, sent to queue.<host>.",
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
			{Key: VideoModel, Title: "Model", About: "FAL video model endpoint.", Help: "Leave empty for the first text-to-video model FAL lists.",
				Default: "", Env: []string{"FAL_VIDEO_MODEL"}, Picks: generationconfig.VideoModelOf(Name)},
			{Key: VideoUpscaleModel, Title: "Upscale model", About: "FAL endpoint that upscales videos.",
				Help: "Leave empty for the first video upscaler FAL lists that takes a factor.", Default: "", NamesOf: upscalers("video"), Advanced: true},
		},
	}})
}
