package pause

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
)

type held struct {
	hooks *server.Service
}

// Registers what the webhooks hold while icebath is paused, and hands them the stop: an event that comes is kept as it came, its sender
// told so, and runs once the stop is lifted
func Register(registry *pause.Registry, hooks *server.Service) {
	registry.Register(held{hooks: hooks})
	host := registry.Host()
	hooks.Pausing(func(profile string) bool {
		_, ok := host.Paused(profile)
		return ok
	})
}

// The events of the profile kept now
func (h held) Holds(cfg *config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Webhooks", Waiting: h.hooks.Held(cfg),
		Resume: "Events that come meanwhile are kept as they came, and run oldest first once the stop is lifted."}}
}

// Runs the events the lifted stop held
func (h held) Resume(ctx context.Context, lifted pause.Stop) {
	h.hooks.RunHeld(ctx, lifted.Profile)
}
