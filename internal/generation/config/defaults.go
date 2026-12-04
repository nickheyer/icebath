package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Registers the generation settings, the service choices offered from the services that make each kind. The service in use and whether
// videos are made are changed on the pages of Images and Videos, and a model is a setting of each service's own. The choices are those of the
// profile whose settings are read
func Register(cfg *config.Config, images, videos func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{
		Key:   ImageKey,
		Title: "Images",
		About: "Image generation services",
		Group: config.GroupMedia,
		Order: 10,
		Settings: []config.Setting{
			{Key: ImageProvider, Title: "Service", About: "Service for generating images.", Default: Auto, OptionsOf: images,
				Custom: true},
			{Key: ImageParallel, Title: "Concurrency", About: "Maximum images to generate simultaneously.", Default: 4,
				Counts: "images", Least: config.Num(MinParallel), Most: config.Num(MaxParallel)},
			{Key: ImageDebug, Title: "Debug", About: "Save image requests as JSON in the profile's logs folder.", Default: false,
				Env: []string{"IMAGE_TOOLS_DEBUG"}, Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:   VideoKey,
		Title: "Videos",
		About: "Video generation services",
		Group: config.GroupMedia,
		Order: 20,
		Settings: []config.Setting{
			{Key: VideoEnabled, Title: "Videos", About: "Allow video generation from text or images.", Default: false,
				Custom: true},
			{Key: VideoProvider, Title: "Service", About: "Service for generating videos.", Default: Auto, OptionsOf: videos,
				Custom: true},
		},
	}})
}
