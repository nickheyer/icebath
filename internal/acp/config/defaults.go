package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Editors",
		About: "How code editors reach the agent",
		Group: config.GroupApp,
		Order: 42,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Answer editors", About: "Answer the editors that speak the Agent Client Protocol to this profile.",
				Help:    "An editor reaches the agent at /acp of the address of the server, over a WebSocket, with the key of the API.",
				Default: false},
			{Key: Edits, Title: "Edits", About: "When the agent asks in the editor before it changes a file.",
				Help: "Each session an editor makes starts this way, and the editor can change it for the session.", Default: toolsconfig.EditsAsk,
				Options: config.Options(toolsconfig.Edits()...)},
			{Key: ToolOutputLimit, Title: "Tool result length", About: "The most characters an editor is shown of each tool result.",
				Help: "A longer result is cut, with a note of how much was left out.", Default: 20000, Zero: "All of it", Counts: "characters",
				Least: config.Num(0), Advanced: true},
		},
	}})
}
