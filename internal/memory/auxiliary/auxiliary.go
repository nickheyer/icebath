package auxiliary

import (
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
)

// The helper model that turns the person's message into the question memory is searched with
type tasks struct{}

func Register(host *auxiliary.Auxiliary) {
	host.Register(tasks{})
}

// alpha's memory_query_rewrite: its model, effort and time limit as every task's, on or off, fast as it is on the path of every turn
func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: memoryconfig.RewriteTask, Title: "Memory search", About: "The model that makes a message a question for memory",
		Order: 66, Timeout: memoryconfig.RewriteTimeout, Critical: true, Effort: "none", Settings: []config.Setting{
			{Key: memoryconfig.RewriteEnabled, Title: "Rewrite messages", About: "Make each message a question about you before memory is searched.",
				Help: "Past the time limit, or with no good question, memory is searched with the message itself.", Default: false},
		}}}
}
