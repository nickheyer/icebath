package googlemeet

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
)

type held struct {
	calls  *meet.Meet
	config *config.Config
}

// Registers what the calls of Google Meet hold while icebath is paused: no call is taken up, and the bot leaves the calls it is in as a
// stop comes into force
func registerPause(registry *pause.Registry, cfg *config.Config, calls *meet.Meet) {
	registry.Register(held{calls: calls, config: cfg})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Google Meet calls", Waiting: -1,
		Resume: "The bot leaves the calls it is in, and a call asked for meanwhile is taken up once the stop is lifted."}}
}

// Has the bot leave the calls this icebath drives of the scope of the stop. How many it left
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
