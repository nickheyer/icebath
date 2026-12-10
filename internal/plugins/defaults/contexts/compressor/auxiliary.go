package compressor

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/contexts/compressor/engine"
)

type tasks struct{}

func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: engine.Task, Title: "Summaries", About: "The model that summarizes long sessions", Order: 20, Timeout: 120,
		Least: 300 * time.Second, Critical: true,
		Settings: []config.Setting{
			{Key: engine.AuxWindow, Title: "Context window", About: "How much text the summary model can read at once.",
				Help: "Set this only when icebath gets the size wrong.", Default: 0, Empty: true, Counts: "tokens", Least: config.Num(1),
				Advanced: true},
		}}}
}
