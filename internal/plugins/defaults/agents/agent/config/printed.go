package config

import "github.com/nickheyer/icebath/v2/internal/config"

// How a session run from the command line prints in the terminal: the markup of each reply, and the layout of the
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

// Section of how a session run from the command line prints, the same for every profile
func printed() config.Section {
	return config.Section{
		Key:    PrintedKey,
		Global: true,
		Title:  "Command line sessions",
		About:  "Reply formatting for command line sessions",
		Group:  config.GroupApp,
		Order:  29,
		Settings: []config.Setting{
			{Key: Markup, Title: "Reply markup", About: "How to display Markdown in command line replies.",
				Help:    "Piped or redirected output always preserves the original Markdown.",
				Default: MarkupStrip, Options: config.Options(
					config.Option{Value: MarkupStrip, Title: "Plain text", About: "Remove Markdown formatting"},
					config.Option{Value: MarkupRender, Title: "Formatted", About: "Format headings, emphasis, lists and code"},
					config.Option{Value: MarkupRaw, Title: "Raw", About: "Preserve the original Markdown"},
				)},
			{Key: Layout, Title: "Transcript layout", About: "Layout for replies and tool calls when quiet mode is off.",
				Default: LayoutModern, Advanced: true, Options: config.Options(
					config.Option{Value: LayoutModern, Title: "Bars", About: "Title bars above replies and markers before tools"},
					config.Option{Value: LayoutClassic, Title: "Boxes", About: "Bordered replies with tool calls in the margin"},
				)},
		},
	}
}
