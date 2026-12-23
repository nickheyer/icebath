package googlemeet

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
)

type held struct {
	calls  *meet.Meet
	config *config.Config
}

// registerPause registers Google Meet pause handling so active calls exit when paused.
func registerPause(registry *pause.Registry, cfg *config.Config, calls *meet.Meet) {
	registry.Register(held{calls: calls, config: cfg})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Google Meet calls", Waiting: -1,
		Resume: "The bot leaves active calls, and pending join requests resume once the pause is lifted."}}
}

// Halt exits active calls driven by this instance within stop's scope and returns the count.
func (h held) Halt(_ context.Context, stop pause.Stop) int {
	left := 0
	for _, profile := range h.calls.Driving() {
		if stop.Profile != "" && stop.Profile != profile {
			continue
		}
		if _, err := h.calls.Leave(h.config.In(profile)); err == nil {
			left++
		}
	}
	return left
}
