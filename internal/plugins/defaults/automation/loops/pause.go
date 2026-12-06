package loops

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
)

type held struct{}

// Registers what the loops and heartbeats hold while icebath is paused: a profile a stop holds is passed over, so no wakeup of it comes
func registerPause(registry *pause.Registry) {
	registry.Register(held{})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Loops and heartbeats", Waiting: -1,
		Resume: "A wakeup due in the meantime runs when the stop is lifted, once per loop regardless of missed wakeups."}}
}
