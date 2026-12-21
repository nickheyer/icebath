package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
)

// Styles lists the hatching styles offered in settings and the /hatch form.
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
		About: "Companion that reacts to the agent's work",
		Group: config.GroupApp,
		Order: 30,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Enabled", About: "Show the pet beside the session window.",
				Help: "The pet hides when the window is too small.", Default: false, Slash: "pet"},
			{Key: Chosen, Title: "Selected", About: "Installed pet to display.", Help: "Leave empty to show the first installed pet.", Empty: true,
				Default: "", Picks: PickPet, Slash: "pet"},
			{Key: Drawing, Title: "Rendering", About: "How the terminal draws the pet.",
				Help: "Automatic uses the best method the terminal supports.", Default: pictures.Auto, Slash: "pet",
				Clients: []string{config.ClientTUI}, Options: config.Options(
					config.Option{Value: pictures.Auto, Title: "Automatic", About: "Best supported graphics protocol"},
					config.Option{Value: pictures.Kitty, Title: "Kitty graphics", About: "Images in kitty, Ghostty, WezTerm, and Konsole"},
					config.Option{Value: pictures.ITerm, Title: "iTerm2 images", About: "Images in iTerm2, WezTerm, and VS Code"},
					config.Option{Value: pictures.Sixel, Title: "Sixel", About: "Images in foot, xterm, Windows Terminal, and others"},
					config.Option{Value: pictures.Blocks, Title: "Text blocks", About: "Colored blocks supported by all terminals"},
					config.Option{Value: pictures.Off, Title: "Off", About: "Hide the pet"},
				)},
			{Key: Size, Title: "Size", About: "The pet's scale, such as 0.5 for half size.", Default: pet.DefaultScale,
				Counts: "times", Least: config.Num(pet.MinScale), Most: config.Num(pet.MaxScale), Slash: "pet"},
			{Key: Width, Title: "Text width", About: "Pet width in terminal columns when using text blocks.",
				Help: "Leave empty to calculate width from Size.", Default: 0, Empty: true, Counts: "columns", Least: config.Num(1),
				Most: config.Num(pet.MostCols), Advanced: true, Clients: []string{config.ClientTUI}},
			{Key: Sleep, Title: "Sleep delay", About: "Put the pet to sleep after this much inactivity.",
				Help: "Pauses animation and rendering until activity resumes.", Default: DefaultSleep, Unit: time.Minute,
				Empty: true, Min: config.Bound(time.Minute), Advanced: true},
			{Key: Look, Title: "Follow activity", About: "Turn toward the pointer and window activity.",
				Help: "Only pets with looking poses can follow activity.", Default: true,
				Slash: "pet"},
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
			{Key: HatchLooking, Title: "Looking poses", About: "Draw looking poses so the pet turns toward the pointer.",
				Help: "Generates one extra image. Failed attempts can bring the total to three for these poses.", Default: false},
		},
	}})
}
