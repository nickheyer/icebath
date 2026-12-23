package compressor

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/contexts/compressor/engine"
)

type tasks struct{}

func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: engine.Task, Title: "Summaries", About: "Model used to summarize long sessions", Order: 20, Timeout: 120,
		Least: 300 * time.Second, Critical: true,
		Settings: []config.Setting{
			{Key: engine.AuxWindow, Title: "Context window", About: "Maximum context window size for the summary model.",
				Help: "Set this only when icebath detects the wrong context window size.", Default: 0, Empty: true, Counts: "tokens", Least: config.Num(1),
				Advanced: true},
		}}}
}
