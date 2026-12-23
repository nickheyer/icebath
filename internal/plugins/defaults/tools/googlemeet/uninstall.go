package googlemeet

import (
	"context"
	"strconv"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
)

type left struct{}

// registerUninstall registers leftover cleanup for Google Meet.
func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns orphaned PulseAudio virtual-microphone modules left loaded after crashed calls.
func (left) Leftovers(ctx context.Context, _ *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	for _, id := range meet.Leftover(ctx) {
		out = append(out, uninstall.Leftover{Title: "Google Meet audio module", Where: strconv.Itoa(id), Part: uninstall.Program, Runs: true,
			Remove: func(ctx context.Context) error { return meet.Unload(ctx, []int{id}) }})
	}
	return out
}
