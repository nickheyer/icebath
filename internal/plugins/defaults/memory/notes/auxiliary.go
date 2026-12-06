package notes

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// The helper model that reviews a session for what to keep
type tasks struct {
	tools *tools.Registry
}

func registerAuxiliary(registry *auxiliary.Registry, toolset *tools.Registry) {
	registry.Register(tasks{tools: toolset})
}

// Every tool by name, the choices of the tools a review may call besides its own
func (t tasks) choices() []config.Option {
	var options []config.Option
	for _, def := range t.tools.Tools() {
		options = append(options, config.Option{Value: def.Name, Title: def.Label(), About: def.About})
	}
	return options
}

func (t tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: memoryconfig.ReviewTask, Title: "Memory reviews", About: "The model that reviews a session for what to remember",
		Order: 65, Session: true, Settings: []config.Setting{
			{Key: memoryconfig.ReviewEnabled, Title: "Automatic", About: "Review the session every so often for what to remember.",
				Help: "/refine reviews it whenever you ask, also when this is off.", Default: false},
			{Key: memoryconfig.ReviewExtraTools, Title: "Tools", About: "Tools a review may use besides memory, skills, file reading and search.",
				Default: []string{}, Empty: true, Options: t.choices, Advanced: true},
			{Key: memoryconfig.ReviewBudget, Title: "Budget", About: "The most a whole review may send to the model.",
				Help: "Empty uses three quarters of the model's window.", Default: 0, Counts: "tokens", Empty: true, Least: config.Num(1),
				Advanced: true},
			{Key: memoryconfig.ReviewDefer, Title: "Wait", About: "Whether a review waits until the session it reviews stops replying.",
				Default: memoryconfig.DeferAuto, Advanced: true, Options: config.Options(
					config.Option{Value: memoryconfig.DeferAuto, Title: "Automatic", About: "Wait while the session replies, so both don't share the model"},
					config.Option{Value: memoryconfig.DeferNever, Title: "Never", About: "Start each review at once"},
				)},
			{Key: memoryconfig.ReviewDeferAge, Title: "Limit", About: "How long a held review waits before it starts anyway.",
				Default: 30 * time.Minute, Advanced: true},
		}}}
}
