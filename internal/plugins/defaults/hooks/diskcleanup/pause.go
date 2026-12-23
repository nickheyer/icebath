package diskcleanup

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
)

type held struct {
	cleanup *cleanup.Cleanup
}

// registerPause registers the pause hold and halter for scheduled and active disk cleanup sweeps.
func registerPause(registry *pause.Registry, tidy *cleanup.Cleanup) {
	registry.Register(held{cleanup: tidy})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Disk cleanup", Waiting: -1, Resume: "Any due cleanup will run once the pause is lifted."}}
}

// Halt cancels active cleanup sweeps matching stop without blocking and returns the number of sweeps signaled.
func (h held) Halt(_ context.Context, stop pause.Stop) int {
	if h.cleanup == nil {
		return 0
	}
	return h.cleanup.Cancel(stop.Profile)
}
