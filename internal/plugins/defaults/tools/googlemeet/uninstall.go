package googlemeet

import (
	"context"
	"strconv"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
)

type left struct{}

// Register adds the Google Meet registrant. The bot's browser, transcripts and sign-in are in the profile folder and are removed with it.
func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns the PulseAudio modules for the bot's virtual microphones, which a call loads while it runs and a crashed call leaves
// loaded. Each module is its own item.
func (left) Leftovers(ctx context.Context, _ *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	for _, id := range meet.Leftover(ctx) {
		out = append(out, uninstall.Leftover{Title: "Google Meet audio module", Where: strconv.Itoa(id), Part: uninstall.Program, Runs: true,
			Remove: func(ctx context.Context) error { return meet.Unload(ctx, []int{id}) }})
	}
	return out
}
