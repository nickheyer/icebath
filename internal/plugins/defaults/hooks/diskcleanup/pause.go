package diskcleanup

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
)

type held struct{}

// registerPause registers the pause hold preventing scheduled disk cleanup during a pause.
func registerPause(registry *pause.Registry) {
	registry.Register(held{})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Disk cleanup", Waiting: -1, Resume: "Any due cleanup will run once the pause is lifted."}}
}
