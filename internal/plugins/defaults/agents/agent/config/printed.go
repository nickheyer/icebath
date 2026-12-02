package config

import "github.com/nickheyer/icebath/v2/internal/config"

// How a chat run of the command line, icebath chat and icebath -z, prints in the terminal: the markup of each reply, and the layout of the
// transcript a run that is not quiet prints. Kept once for every profile, so the section sits at the top beside the agent's
const (
	PrintedKey = "agent_command_line"
	Markup     = PrintedKey + ".markup"
	Layout     = PrintedKey + ".layout"
)

// Values of Markup: the marks of markdown taken out, drawn as the app draws them, or kept as the model wrote them
const (
	MarkupStrip  = "strip"
	MarkupRender = "render"
	MarkupRaw    = "raw"
)

// Values of Layout: bars and a mark before each tool line, or each reply between two rules with its title
const (
	LayoutModern  = "modern"
	LayoutClassic = "classic"
)

// Section of how a chat run of the command line prints, the same for every profile
func printed() config.Section {
	return config.Section{
		Key:    PrintedKey,
		Global: true,
		Title:  "Command line chat",
		About:  "How a chat run prints replies in the terminal",
		Group:  config.GroupApp,
		Order:  29,
		Settings: []config.Setting{
			{Key: Markup, Title: "Reply markup", About: "How the markup of a reply shows when a chat run prints it.",
				Help:    "Such as icebath chat or icebath -z. A reply printed to a pipe or a file is always as written.",
				Default: MarkupStrip, Options: config.Options(
					config.Option{Value: MarkupStrip, Title: "Plain text", About: "The marks taken out, the words kept"},
					config.Option{Value: MarkupRender, Title: "Drawn", About: "Headings, bold, lists and code drawn as in the app"},
					config.Option{Value: MarkupRaw, Title: "As written", About: "The marks shown as the model wrote them"},
				)},
			{Key: Layout, Title: "Transcript layout", About: "How a chat run that is not quiet lays out the reply and the tools it runs.",
				Default: LayoutModern, Advanced: true, Options: config.Options(
					config.Option{Value: LayoutModern, Title: "Bars", About: "A bar and a title above each reply, a mark before each tool"},
					config.Option{Value: LayoutClassic, Title: "Boxes", About: "Each reply between two rules, tools in a margin"},
				)},
		},
	}
}
