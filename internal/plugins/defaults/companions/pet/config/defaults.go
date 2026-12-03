package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/pkg/pet"
)

// Styles a pet is hatched in, as the setting and the form of /hatch offer them
var Styles = []config.Option{
	{Value: "auto", Title: "Game sprite", About: "Crisp pixel art with a dark outline, as petdex pets are"},
	{Value: "pixel", Title: "Pixel art", About: "Square pixels and a small palette"},
	{Value: "plush", Title: "Plush toy", About: "A soft stuffed toy"},
	{Value: "clay", Title: "Clay", About: "A figure of soft clay"},
	{Value: "sticker", Title: "Sticker", About: "A glossy die-cut sticker"},
	{Value: "flat-vector", Title: "Flat mascot", About: "Flat shapes, as a logo mascot is drawn"},
	{Value: "3d-toy", Title: "Toy", About: "A glossy toy figure"},
	{Value: "painterly", Title: "Painted", About: "Soft brush strokes"},
}

func Register(cfg *config.Config, services *generation.Generation) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Pet",
		About: "A small companion that reacts to the agent's work",
		Group: config.GroupApp,
		Order: 30,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Shown", About: "Show a small animated companion that reacts to the agent's work.",
				Help: "It sits beside the window in view, and gives way when the terminal is too small for it.", Default: false, Slash: "pet"},
			{Key: Chosen, Title: "Which one", About: "Which installed pet is shown.", Help: "Empty shows the first pet installed.", Empty: true,
				Default: "", Picks: PickPet, Slash: "pet"},
			{Key: Drawing, Title: "Drawn with", About: "How the pet is drawn in your terminal.",
				Help: "Automatic asks the terminal what it can draw and takes the best of it.", Default: DrawAuto, Slash: "pet",
				Options: config.Options(
					config.Option{Value: DrawAuto, Title: "Automatic", About: "The best way this terminal is found to draw"},
					config.Option{Value: DrawKitty, Title: "Kitty graphics", About: "Images, in kitty, Ghostty, WezTerm and Konsole"},
					config.Option{Value: DrawITerm, Title: "iTerm2 images", About: "Images, in iTerm2, WezTerm and VS Code"},
					config.Option{Value: DrawSixel, Title: "Sixel", About: "Images, in foot, xterm, Windows Terminal and others"},
					config.Option{Value: DrawText, Title: "Text blocks", About: "Colored text blocks, which work everywhere"},
					config.Option{Value: DrawOff, Title: "Off", About: "No pet is drawn"},
				)},
			{Key: Size, Title: "Size", About: "How large the pet is drawn: 1 is the size it was made at, 0.5 is half of that.", Default: pet.DefaultScale,
				Counts: "times", Least: config.Num(pet.MinScale), Most: config.Num(pet.MaxScale), Slash: "pet"},
			{Key: Width, Title: "Text width", About: "How many columns the pet takes when it is drawn in text blocks.",
				Help: "Empty works the width out from Size.", Default: 0, Empty: true, Counts: "columns", Least: config.Num(1), Advanced: true},
			{Key: Sleep, Title: "Sleeps after", About: "How long nothing happens before the pet falls asleep.",
				Help: "Asleep, it stays still and draws nothing until something happens.", Default: DefaultSleep, Unit: time.Minute,
				Empty: true, Min: config.Bound(time.Minute), Advanced: true},
			{Key: Look, Title: "Looks around", About: "The pet turns toward the pointer and toward what happens in the window.",
				Help: "Only pets drawn looking every way can, as a tenth of the pets of petdex are. Off, it keeps to its own moves.", Default: true,
				Slash: "pet"},
			{Key: Index, Title: "Index", About: "The address of the list of pets that can be installed.",
				Help: "Pets of the list are fetched only from the site that serves the list.", Default: pet.Index, Starts: []string{"https://", "http://"},
				Advanced: true},
		},
	}, {
		Key:    Hatch,
		Parent: Key,
		Title:  "Hatching",
		About:  "How /hatch draws a pet from what you describe",
		Settings: []config.Setting{
			{Key: HatchService, Title: "Image service", About: "The service that draws the pets you hatch.",
				Help:    "It must take a picture to draw from, as OpenAI and OpenRouter do. Left empty, hatching uses the service of /images.",
				Default: "", Empty: true,
				OptionsOf: func(values *config.Config) []config.Option {
					var out []config.Option
					for _, service := range services.Making(values, generation.Image) {
						out = append(out, config.Option{Value: service.Name, Title: service.Title, About: service.About(generation.Image)})
					}
					return out
				}},
			{Key: HatchStyle, Title: "Style", About: "How the pets you hatch are drawn.", Default: "auto", Options: config.Options(Styles...)},
			{Key: HatchLooks, Title: "First looks", About: "How many looks are drawn for you to pick from before the moves are drawn.",
				Help: "Each look is one more image the service draws, and charges for.", Default: 1, Counts: "looks",
				Least: config.Num(1), Most: config.Num(MostLooks)},
			{Key: HatchLooking, Title: "Looking around", About: "Draw the pet looking every way too, so it can turn toward the pointer.",
				Help: "It is one more row of poses: one more image the service draws, three at most if it comes out wrong.", Default: false},
		},
	}})
}
