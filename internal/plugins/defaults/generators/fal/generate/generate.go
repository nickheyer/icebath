package generate

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	falconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/config"
)

// Services is the FAL image and video generation registrant.
type Services struct{}

// Register adds the FAL services to registry and returns them so the plugin can list upscalers in its settings.
func Register(registry *generation.Registry) Services {
	registry.Register(Services{})
	return Services{}
}

// Upscalers lists the FAL upscale models for kind ("image" or "video") as setting options.
func (Services) Upscalers(values *config.Config, kind string) []config.Option {
	return upscalerNames(values, kind)
}

func (Services) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  falconfig.Name,
		Title: "FAL",
		Ready: ready,
		Setup: generation.Setup{Badge: "paid", Key: falconfig.APIKey, Prompt: "FAL API key", Link: falconfig.KeyLink},
		Images: &generation.Images{
			About:    "Many image models with edits, requires a FAL API key",
			Section:  falconfig.Key,
			Model:    falconfig.Model,
			Models:   imageModels,
			Default:  imageDefault,
			Takes:    imageTakes,
			Generate: drawImage,
			Upscale:  upscaleImage,
		},
		Videos: &generation.Videos{
			About:    "Many video models from text or image, requires a FAL API key",
			Section:  falconfig.VideoKey,
			Model:    falconfig.VideoModel,
			Models:   videoModels,
			Default:  videoDefault,
			Takes:    videoTakes,
			Generate: makeVideo,
		},
	}}
}
