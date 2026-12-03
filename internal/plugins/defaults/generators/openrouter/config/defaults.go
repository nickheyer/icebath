package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: generationconfig.ImageKey,
		Title:  "OpenRouter",
		About:  "Many image models through one OpenRouter account",
		Order:  40,
		Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "The OpenRouter model that makes images.", Help: "Any model ID of OpenRouter works too.",
				Default: DefaultImageModel, Picks: generationconfig.ImageModelOf(Name)},
			{Key: AspectRatio, Title: "Aspect", About: "The exact shape of image to ask for.", Help: "Empty takes the shape the agent asks for.",
				Default: "", Empty: true},
			{Key: Resolution, Title: "Resolution", About: "The resolution of image to ask for.", Help: "Empty leaves it to the model.",
				Default: "", Empty: true},
			{Key: Quality, Title: "Quality", About: "The image quality to ask for.", Help: "Empty leaves it to the model.", Default: "",
				Empty: true},
			{Key: Background, Title: "Background", About: "The background to ask for.", Help: "Empty leaves it to the model.", Default: "",
				Empty: true},
			{Key: OutputFormat, Title: "Format", About: "The image file type to ask for.", Help: "Empty leaves it to the model.", Default: "",
				Empty: true},
			{Key: Count, Title: "Count", About: "How many images one request makes.", Default: 1, Counts: "images", Least: config.Num(1)},
			{Key: Surface, Title: "Request", About: "Which kind of OpenRouter request makes images.", Help: "Empty picks one by the model.",
				Default: "", Empty: true,
				Options: config.Options(
					config.Option{Value: "images", Title: "Image", About: "A request to the OpenRouter image service"},
					config.Option{Value: "chat", Title: "Chat", About: "A chat request that answers with an image"},
				), Advanced: true},
			{Key: Timeout, Title: "Timeout", About: "How long one image request may take before it is given up.", Default: 5 * time.Minute,
				Min: config.Bound(time.Second), Advanced: true},
			{Key: OutputCompression, Title: "Compression", About: "The compression of jpeg and webp images.",
				Help: "100 compresses the most. Empty leaves it to the model.", Default: 0, Nullable: true, Least: config.Num(0),
				Most: config.Num(100), Advanced: true},
			{Key: Seed, Title: "Seed", About: "The fixed seed that makes the same image again.", Help: "Empty makes a new one each time.",
				Default: 0, Nullable: true, Least: config.Num(0), Counts: config.Plain, Advanced: true},
		},
	}})
	cfg.Register(config.Sections{{
		Key:    VideoKey,
		Parent: generationconfig.VideoKey,
		Title:  "OpenRouter",
		About:  "Many video models through one OpenRouter account",
		Order:  30,
		Settings: []config.Setting{
			{Key: VideoModel, Title: "Model", About: "The OpenRouter model that makes videos.", Help: "Any video model ID of OpenRouter works too.",
				Default: DefaultVideoModel, Picks: generationconfig.VideoModelOf(Name)},
		},
	}})
}
