package webhooks

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
)

type held struct {
	hooks *server.Service
}

// registerPause registers the pause handler so incoming webhook events are queued while paused.
func registerPause(registry *pause.Registry, hooks *server.Service) {
	registry.Register(held{hooks: hooks})
	host := registry.Host()
	hooks.Pausing(func(profile string) bool {
		_, ok := host.Paused(profile)
		return ok
	})
}

// Holds reports the count of webhook events currently queued during pause.
func (h held) Holds(cfg *config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Webhooks", Waiting: h.hooks.Held(cfg),
		Resume: "Events received while paused are queued and processed oldest first when pause is lifted."}}
}

// Resume processes webhook events queued while paused.
func (h held) Resume(ctx context.Context, lifted pause.Stop) {
	h.hooks.RunHeld(ctx, lifted.Profile)
}
