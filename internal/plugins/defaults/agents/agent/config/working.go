package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Global notification and progress-display keys shared across all profiles.
const (
	WorkingKey   = "agent_working"
	BellDone     = WorkingKey + ".bell_done"
	BellQuestion = WorkingKey + ".bell_question"
	BellFailed   = WorkingKey + ".bell_failed"
	BellAfter    = WorkingKey + ".bell_after"
	Interim      = WorkingKey + ".interim"
	AgentsHint   = WorkingKey + ".agents_hint"
)

// working returns the global notifications settings section.
func working() config.Section {
	return config.Section{
		Key:    WorkingKey,
		Global: true,
		Title:  "Notifications",
		About:  "Bells and progress messages",
		Group:  config.GroupApp,
		Order:  28,
		Settings: []config.Setting{
			{Key: BellDone, Title: "Reply bell", About: "Ring the terminal bell when a reply finishes.", Default: false,
				Clients: []string{config.ClientTUI}},
			{Key: BellQuestion, Title: "Input bell", About: "Ring the terminal bell when the agent needs approval or an answer.",
				Default: false, Clients: []string{config.ClientTUI}},
			{Key: BellFailed, Title: "Error bell", About: "Ring the terminal bell when a reply fails.", Default: false,
				Clients: []string{config.ClientTUI}},
			{Key: BellAfter, Title: "Bell threshold", About: "Ring for replies that take at least this long.",
				Help: "Questions ignore this threshold. The bell stays silent while you type in the session.", Default: time.Duration(0),
				Min: config.Bound(0), Unit: time.Second, Clients: []string{config.ClientTUI}},
			{Key: Interim, Title: "Progress messages", About: "Show progress messages between tool calls.",
				Help: "When disabled, show only tool calls and the final answer.", Default: true, Scope: config.ScopeGlobal, Advanced: true},
			{Key: AgentsHint, Title: "Subagent hint", About: "Show the agents view shortcut when subagents start.",
				Default: true, Advanced: true, Clients: []string{config.ClientTUI}},
		},
	}
}
