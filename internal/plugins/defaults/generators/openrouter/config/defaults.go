package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
)

// Register adds the OpenRouter settings. offers lists the values that OpenRouter's listing or refusals state for one request field, such
// as aspect_ratio or quality, for the configured image model. That field's setting offers them.
func Register(cfg *config.Config, offers func(values *config.Config, field string) []config.Option) {
	offered := func(field string) func(values *config.Config) []config.Option {
		return func(values *config.Config) []config.Option { return offers(values, field) }
	}
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "OpenRouter",
		About:  "Image generation through OpenRouter",
		Order:  40,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "OpenRouter image model.", Help: "Leave empty to use the first image model that OpenRouter lists.",
				Default: "", Empty: true, Picks: generationconfig.ImageModelOf(Name)},
			{Key: AspectRatio, Title: "Aspect ratio", About: "Requested image aspect ratio.", Help: "Leave empty to use the aspect ratio requested by the agent.",
				Default: "", Empty: true, NamesOf: offered("aspect_ratio")},
			{Key: Resolution, Title: "Resolution", About: "Requested image resolution.", Help: "Leave empty to use the model default.",
				Default: "", Empty: true, NamesOf: offered("resolution")},
			{Key: Quality, Title: "Quality", About: "Requested image quality.", Help: "Leave empty to use the model default.", Default: "",
				Empty: true, NamesOf: offered("quality")},
			{Key: Background, Title: "Background", About: "Requested background type.", Help: "Leave empty to use the model default.", Default: "",
				Empty: true, NamesOf: offered("background")},
			{Key: OutputFormat, Title: "Format", About: "Output image format.", Help: "Leave empty to use the model default.", Default: "",
				Empty: true, NamesOf: offered("output_format")},
			{Key: Count, Title: "Count", About: "Images to generate per request.", Default: 1, Counts: "images", Least: config.Num(1)},
			{Key: Surface, Title: "API endpoint", About: "API endpoint for image generation.", Help: "Leave empty to choose based on the model.",
				Default: "", Empty: true,
				Options: config.Options(
					config.Option{Value: "images", Title: "Image", About: "Use the image generation API"},
					config.Option{Value: "chat", Title: "Chat", About: "Generate images through the chat API"},
				), Advanced: true},
			{Key: Timeout, Title: "Timeout", About: "Maximum time for an image request.", Default: 5 * time.Minute,
				Min: config.Bound(time.Second), Advanced: true},
			{Key: OutputCompression, Title: "Compression", About: "Compression level for JPEG and WebP images.",
				Help: "100 applies the most compression. Leave empty for the model default.", Default: 0, Nullable: true, Least: config.Num(0),
				Most: config.Num(100), Advanced: true},
			{Key: Seed, Title: "Seed", About: "Fixed seed for repeatable image generation.", Help: "Leave empty for a new seed each time.",
				Default: 0, Nullable: true, Least: config.Num(0), Counts: config.Plain, Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    VideoKey,
		Parent: generationconfig.VideoKey,
		Title:  "OpenRouter",
		About:  "Video generation through OpenRouter",
		Order:  30,
		Settings: []config.Setting{
			{Key: VideoModel, Title: "Model", About: "OpenRouter video model.", Help: "Leave empty to use the first video model that OpenRouter lists.",
				Default: "", Empty: true, Picks: generationconfig.VideoModelOf(Name)},
		},
	}})
}
