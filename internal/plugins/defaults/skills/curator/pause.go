package curator

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
)

type held struct{}

// Register pause holds so scheduled skill curation waits while icebath is paused.
func registerPause(registry *pause.Registry) {
	registry.Register(held{})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Skill curator", Waiting: -1, Resume: "Scheduled runs start after the pause ends."}}
}
