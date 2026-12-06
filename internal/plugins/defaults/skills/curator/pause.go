package curator

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
)

type held struct{}

// Registers what the curator holds while icebath is paused: no profile a stop holds has its skills tidied on its schedule
func registerPause(registry *pause.Registry) {
	registry.Register(held{})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Skill curator", Waiting: -1, Resume: "A run due meanwhile starts once the stop is lifted."}}
}
