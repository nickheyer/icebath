package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Global CLI session output formatting keys.
const (
	PrintedKey = "agent_command_line"
	Markup     = PrintedKey + ".markup"
	Layout     = PrintedKey + ".layout"
)

// Markup values for CLI reply rendering.
const (
	MarkupStrip  = "strip"
	MarkupRender = "render"
	MarkupRaw    = "raw"
)

// Layout values for CLI transcripts.
const (
	LayoutModern  = "modern"
	LayoutClassic = "classic"
)

// printed returns the global CLI session formatting section.
func printed() config.Section {
	return config.Section{
		Key:     PrintedKey,
		Global:  true,
		Title:   "Command line sessions",
		About:   "Reply markup and transcript layout",
		Group:   config.GroupApp,
		Order:   29,
		Clients: []string{config.ClientCLI},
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
