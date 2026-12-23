package auxiliary

import (
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
)

// tasks registers the auxiliary model task that rewrites user messages into memory retrieval queries.
type tasks struct{}

func Register(host *auxiliary.Auxiliary) {
	host.Register(tasks{})
}

// Tasks defines the memory_query_rewrite auxiliary task configuration.
func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: memoryconfig.RewriteTask, Title: "Memory search", About: "Rewrites messages into retrieval questions for memory",
		Order: 66, Timeout: memoryconfig.RewriteTimeout, Critical: true, Effort: "none", Settings: []config.Setting{
			{Key: memoryconfig.RewriteEnabled, Title: "Rewrite messages", About: "Rewrite messages into retrieval questions before searching memory.",
				Help: "On timeout or invalid output, searches memory using the original message.", Default: false},
		}}}
}
