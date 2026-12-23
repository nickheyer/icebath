package notes

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// tasks registers the background memory review auxiliary task.
type tasks struct {
	tools *tools.Registry
}

func registerAuxiliary(registry *auxiliary.Registry, toolset *tools.Registry) {
	registry.Register(tasks{tools: toolset})
}

// choices returns all registered tools as selectable options.
func (t tasks) choices() []config.Option {
	var options []config.Option
	for _, def := range t.tools.Tools() {
		options = append(options, config.Option{Value: def.Name, Title: def.Label(), About: def.About})
	}
	return options
}

func (t tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: memoryconfig.ReviewTask, Title: "Memory reviews", About: "Model that reviews a session for facts and skills to save",
		Order: 65, Session: true, Settings: []config.Setting{
			{Key: memoryconfig.ReviewEnabled, Title: "Automatic", About: "Periodically review the session for facts and skills to save.",
				Help: "/refine runs a review on demand even when this is off.", Default: true},
			{Key: memoryconfig.ReviewExtraTools, Title: "Tools", About: "Additional tools a review can call besides memory, skills, read, and search.",
				Default: []string{}, Empty: true, Options: t.choices, Advanced: true},
			{Key: memoryconfig.ReviewBudget, Title: "Budget", About: "Maximum input tokens a review can send to the model.",
				Help: "Defaults to 75% of the model's context window when left blank.", Default: 0, Counts: "tokens", Empty: true, Least: config.Num(1),
				Advanced: true},
			{Key: memoryconfig.ReviewDefer, Title: "Wait", About: "Whether a review waits until the active session stops replying.",
				Default: memoryconfig.DeferAuto, Advanced: true, Options: config.Options(
					config.Option{Value: memoryconfig.DeferAuto, Title: "Automatic", About: "Wait while the session is replying to avoid model contention"},
					config.Option{Value: memoryconfig.DeferNever, Title: "Never", About: "Start each review immediately"},
				)},
			{Key: memoryconfig.ReviewDeferAge, Title: "Limit", About: "Maximum time a deferred review waits before starting anyway.",
				Default: 30 * time.Minute, Advanced: true},
		}}}
}
