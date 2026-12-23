package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/pkg/pet"
)

// Styles lists the hatching styles offered in settings and by /hatch.
var Styles = []config.Option{
	{Value: "auto", Title: "Game sprite", About: "Crisp pixel art with a dark outline, like petdex pets"},
	{Value: "pixel", Title: "Pixel art", About: "Square pixels and a small palette"},
	{Value: "plush", Title: "Plush toy", About: "A soft stuffed toy"},
	{Value: "clay", Title: "Clay", About: "A soft clay figure"},
	{Value: "sticker", Title: "Sticker", About: "A glossy die-cut sticker"},
	{Value: "flat-vector", Title: "Flat mascot", About: "Flat shapes like a logo mascot"},
	{Value: "3d-toy", Title: "Toy", About: "A glossy toy figure"},
	{Value: "painterly", Title: "Painted", About: "Soft brush strokes"},
}

func Register(cfg *config.Config, services *generation.Generation) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Pet",
		About: "Where pets come from and how new ones hatch",
		Group: config.GroupApp,
		Order: 30,
		Settings: []config.Setting{
			{Key: Index, Title: "Index", About: "Pet catalog URL.",
				Help: "Downloads are restricted to the catalog's host.", Default: pet.Index, Starts: []string{"https://", "http://"},
				Advanced: true},
		},
	}, {
		Key:    Hatch,
		Parent: Key,
		Title:  "Hatching",
		About:  "Create pets from descriptions with /hatch",
		Settings: []config.Setting{
			{Key: HatchService, Title: "Image service", About: "Image generation service for new pets.",
				Help:    "It must accept a reference image. Leave empty to use the /images service.",
				Default: "", Empty: true,
				OptionsOf: func(values *config.Config) []config.Option {
					var out []config.Option
					for _, service := range services.Making(values, generation.Image) {
						out = append(out, config.Option{Value: service.Name, Title: service.Title, About: service.About(generation.Image)})
					}
					return out
				}},
			{Key: HatchStyle, Title: "Style", About: "Default style for new pets.", Default: "auto", Options: config.Options(Styles...)},
			{Key: HatchLooks, Title: "First looks", About: "How many designs to choose from before drawing the pet's movements.",
				Help: "The image service charges for one image per design.", Default: 1, Counts: "looks",
				Least: config.Num(1), Most: config.Num(MostLooks)},
			{Key: HatchLooking, Title: "Looking poses", About: "Draw the 16 looking poses on a new pet's sprite sheet.",
				Help: "Generates one extra image. Failed attempts can bring the total to three for these poses.", Default: false},
		},
	}})
}
