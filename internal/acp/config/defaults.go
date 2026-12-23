package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Editors",
		About: "Connect code editors to the agent",
		Group: config.GroupApp,
		Order: 42,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Enabled", About: "Allow editor connections through the Agent Client Protocol.",
				Help:    "Connect to /acp on the server over WebSocket using the API key.",
				Default: false},
			{Key: Edits, Title: "Edits", About: "When to ask for approval before editing files.",
				Help: "Default for new editor sessions. Editors can override it per session.", Default: toolsconfig.EditsAsk,
				Options: config.Options(toolsconfig.Edits()...)},
			{Key: ToolOutputLimit, Title: "Tool result length", About: "Maximum characters per tool result sent to editors.",
				Help: "Leave empty for no limit. Longer results end with a note about the omitted content.", Default: 0, Empty: true, Counts: "characters",
				Least: config.Num(1), Advanced: true},
		},
	}})
}
