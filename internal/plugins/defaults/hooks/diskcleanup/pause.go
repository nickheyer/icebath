package diskcleanup

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
)

type held struct{}

// Registers what the scheduled disk cleanup holds while icebath is paused: no profile a stop holds is cleaned on its schedule
func registerPause(registry *pause.Registry) {
	registry.Register(held{})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Disk cleanup", Waiting: -1, Resume: "A cleanup due meanwhile runs once the stop is lifted."}}
}
