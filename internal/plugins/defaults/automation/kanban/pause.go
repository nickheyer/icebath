package kanban

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
)

type held struct{}

// registerPause registers the pause hold description for the kanban task dispatcher.
func registerPause(registry *pause.Registry) {
	registry.Register(held{})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Task boards", Waiting: -1,
		Resume: "Ready tasks keep their lanes and start when the pause is lifted, and interrupted attempts are requeued."}}
}
