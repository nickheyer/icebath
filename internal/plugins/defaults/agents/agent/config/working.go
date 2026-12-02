package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// What the chats of the terminal app do while the agent works: ring the bell of the terminal as a reply ends and as the agent waits on the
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

// Section of what the chats of the terminal app do while the agent works, the same for every profile
func working() config.Section {
	return config.Section{
		Key:    WorkingKey,
		Global: true,
		Title:  "While it works",
		About:  "Bells, hints and what shows while the agent works",
		Group:  config.GroupApp,
		Order:  28,
		Settings: []config.Setting{
			{Key: BellDone, Title: "Bell when done", About: "Ring the bell of the terminal when the agent finishes a reply.", Default: false},
			{Key: BellQuestion, Title: "Bell on question", About: "Ring the bell of the terminal when the agent waits on an approval or answers.",
				Default: false},
			{Key: BellFailed, Title: "Bell on failure", About: "Ring the bell of the terminal when a reply fails.", Default: false},
			{Key: BellAfter, Title: "Bell after", About: "Replies shorter than this end without the bell.",
				Help: "The bell for a question rings whatever the length. It never rings while you type in that chat.", Default: time.Duration(0),
				Zero: "Every reply", Min: config.Bound(0), Unit: time.Second},
			{Key: Interim, Title: "Words on the way", About: "Show what the agent writes between tool calls, not only the answer.",
				Help: "Off shows the tool calls and the answer a reply ends with alone.", Default: true, Advanced: true},
			{Key: TokenFlow, Title: "Tokens flowing", About: "Show how many tokens came in so far beside the working sign of a chat.",
				Default: true, Advanced: true},
			{Key: AgentsHint, Title: "Agents view hint", About: "Say which key shows the agents view once a reply starts subagents.",
				Default: true, Advanced: true},
		},
	}
}
