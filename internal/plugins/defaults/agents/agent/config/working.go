package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// What the sessions of the terminal app do while the agent works: ring the bell of the terminal as a reply ends and as the agent waits on the
// person, show what it writes between tool calls, the tokens that came in so far, and which key shows the agents view as subagents start.
// Kept once for every profile, so the section sits at the top beside the agent's
const (
	WorkingKey   = "agent_working"
	BellDone     = WorkingKey + ".bell_done"
	BellQuestion = WorkingKey + ".bell_question"
	BellFailed   = WorkingKey + ".bell_failed"
	BellAfter    = WorkingKey + ".bell_after"
	Interim      = WorkingKey + ".interim"
	TokenFlow    = WorkingKey + ".token_flow"
	AgentsHint   = WorkingKey + ".agents_hint"
)

// Section of what the sessions of the terminal app do while the agent works, the same for every profile
func working() config.Section {
	return config.Section{
		Key:    WorkingKey,
		Global: true,
		Title:  "Notifications",
		About:  "Bells, progress messages and token count",
		Group:  config.GroupApp,
		Order:  28,
		Settings: []config.Setting{
			{Key: BellDone, Title: "Reply bell", About: "Ring the terminal bell when a reply finishes.", Default: false},
			{Key: BellQuestion, Title: "Input bell", About: "Ring the terminal bell when the agent needs approval or an answer.",
				Default: false},
			{Key: BellFailed, Title: "Error bell", About: "Ring the terminal bell when a reply fails.", Default: false},
			{Key: BellAfter, Title: "Bell threshold", About: "Ring for replies that take at least this long.",
				Help: "Questions ignore this threshold. The bell stays silent while you type in the session.", Default: time.Duration(0),
				Min: config.Bound(0), Unit: time.Second},
			{Key: Interim, Title: "Progress messages", About: "Show progress messages between tool calls.",
				Help: "When disabled, show only tool calls and the final answer.", Default: true, Advanced: true},
			{Key: TokenFlow, Title: "Token count", About: "Show received tokens beside the progress indicator.",
				Default: true, Advanced: true},
			{Key: AgentsHint, Title: "Subagent hint", About: "Show the agents view shortcut when subagents start.",
				Default: false, Advanced: true},
		},
	}
}
