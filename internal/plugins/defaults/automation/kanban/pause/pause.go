package pause

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
)

type held struct{}

// Registers what the dispatcher of the boards holds while icebath is paused: it starts no task of a profile a stop holds
func Register(registry *pause.Registry) {
	registry.Register(held{})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Task boards", Waiting: -1,
		Resume: "Ready tasks keep their lanes and start once the stop is lifted, and attempts cut off go back to wait their turn."}}
}
