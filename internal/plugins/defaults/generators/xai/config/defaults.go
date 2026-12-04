package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
)

func Register(cfg *config.Config) {
	// Storage settings of images or videos, the noun being the plural word for what is kept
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
			{Key: ImageModel, Title: "Model", About: "xAI image model.", Default: DefaultImageModel, Env: []string{"XAI_IMAGE_MODEL"},
				Picks: generationconfig.ImageModelOf(Name)},
			{Key: Resolution, Title: "Resolution", About: "Generated image resolution.", Default: "1k",
				Options: config.Options(config.Option{Value: "1k", Title: "1K", About: "About one megapixel"}, config.Option{Value: "2k", Title: "2K",
					About: "About four megapixels"})},
		}, storage(ImageKey, "images")...),
	}})
	cfg.Register(config.Sections{{
		Key:    VideoKey,
		Parent: generationconfig.VideoKey,
		Title:  "xAI",
		About:  "Video generation, editing, and extension through xAI",
		Order:  20,
		Settings: append([]config.Setting{
			{Key: VideoModel, Title: "Model", About: "xAI text-to-video model.",
				Help: "Image-to-video generation always uses Grok Imagine Video 1.5.", Default: DefaultVideoModel,
				Picks: generationconfig.VideoModelOf(Name)},
		}, storage(VideoKey, "videos")...),
	}})
}
