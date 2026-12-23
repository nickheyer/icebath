package loops

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
)

type held struct{}

// registerPause registers the pause hold behavior for recurring loops and heartbeats.
func registerPause(registry *pause.Registry) {
	registry.Register(held{})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Loops and heartbeats", Waiting: -1,
		Resume: "Due wakeups run once per loop when the pause is lifted, regardless of missed ticks."}}
}
