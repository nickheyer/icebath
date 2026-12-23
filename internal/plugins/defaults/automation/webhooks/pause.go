package webhooks

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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

// Holds reports the count and disk usage of webhook events currently queued during pause.
func (h held) Holds(cfg *config.Config) []pause.Hold {
	waiting, used := h.hooks.HeldUsage(cfg)
	resume := "Events received while paused are queued and processed oldest first when pause is lifted."
	if waiting > 0 {
		resume += " Currently queued: " + strs.Count(waiting, "event") + " (" + strs.Bytes(used) + ")."
	}
	// Events the last replay could not read wait too, and stay queued until their files can be read.
	switch unread, folder := h.hooks.Unread(cfg); {
	case unread == 1:
		resume += " One queued event could not be read and remains in " + fsx.Tilde(folder) + " until the file is readable."
	case unread > 1:
		resume += " " + strs.Count(unread, "queued event") + " could not be read and remain in " + fsx.Tilde(folder) +
			" until the files are readable."
	}
	return []pause.Hold{{Title: "Webhooks", Waiting: waiting, Resume: resume}}
}

// Resume processes webhook events queued while paused.
func (h held) Resume(ctx context.Context, lifted pause.Stop) {
	h.hooks.RunHeld(ctx, lifted.Profile)
}
