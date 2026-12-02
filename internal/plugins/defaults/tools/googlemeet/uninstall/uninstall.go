package uninstall

import (
	"context"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
)

type left struct{}

// What the bot leaves outside the folders of the profiles: the virtual microphones of its calls, loaded into PulseAudio while a call goes on
// and left loaded by one that crashed. Its browser, transcripts and sign-in are in the profile's folder and go with it
func Register(registry *uninstall.Registry) {
	registry.Register(left{})
}

func (left) Leftovers(ctx context.Context, _ *config.Config) []uninstall.Leftover {
	ids := meet.Leftover(ctx)
	if len(ids) == 0 {
		return nil
	}
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = strconv.Itoa(id)
	}
	return []uninstall.Leftover{{Title: "Virtual microphones of Google Meet calls", Where: "PulseAudio modules " + strings.Join(names, ", "),
		Part: uninstall.Program, Runs: true, Remove: func(ctx context.Context) error { return meet.Unload(ctx, ids) }}}
}
