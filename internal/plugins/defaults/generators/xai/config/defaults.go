package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
)

// Register adds xAI image and video settings, using resolutions to offer learned resolution options.
func Register(cfg *config.Config, resolutions func(values *config.Config) []config.Option) {
	// storage builds xAI storage settings for images or videos.
	storage := func(key, noun string) []config.Setting {
		return []config.Setting{
			{Key: key + StorageEnabled, Title: "Storage", About: "Store generated " + noun + " in xAI storage for reusable links.",
				Help: "Storage charges may apply.", Default: false},
			{Key: key + StoragePublic, Title: "Public", About: "Create public links for " + noun + " in xAI storage.", Default: false},
			{Key: key + StorageExpires, Title: "Expiry", About: "Retention period for stored " + noun + ".", Default: time.Duration(0),
				Empty: true, Min: config.Bound(time.Second), Max: config.Bound(30 * 24 * time.Hour)},
		}
	}
	cfg.Register(config.Sections{{
		Key:    ImageKey,
		Parent: generationconfig.ImageKey,
		Title:  "xAI",
		About:  "Image generation and editing through xAI",
		Order:  50,
		Settings: append([]config.Setting{
			{Key: ImageModel, Title: "Model", About: "xAI image model.", Help: "Leave empty to use the first image model that xAI lists.",
				Default: "", Empty: true, Env: []string{"XAI_IMAGE_MODEL"}, Picks: generationconfig.ImageModelOf(Name)},
			{Key: Resolution, Title: "Resolution", About: "Generated image resolution.", Help: "Leave empty to use the model's default resolution.",
				Default: "", Empty: true, NamesOf: resolutions},
		}, storage(ImageKey, "images")...),
	}})
	cfg.Register(config.Sections{{
		Key:    VideoKey,
		Parent: generationconfig.VideoKey,
		Title:  "xAI",
		About:  "Video generation, editing, and extension through xAI",
		Order:  20,
		Settings: append([]config.Setting{
			{Key: VideoModel, Title: "Model", About: "xAI video model.",
				Help: "Leave empty to use the first listed xAI video model matching the input modality.", Default: "", Empty: true,
				Picks: generationconfig.VideoModelOf(Name)},
		}, storage(VideoKey, "videos")...),
	}})
}
