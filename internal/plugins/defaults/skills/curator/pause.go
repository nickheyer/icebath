package curator

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/server"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type held struct {
	curator *server.Curator
}

// Register pause holds so scheduled skill curation waits while icebath is paused.
func registerPause(registry *pause.Registry, curator *server.Curator) {
	registry.Register(held{curator: curator})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Skill curator", Waiting: -1, Resume: "Scheduled runs start after the pause ends."}}
}

func (h held) Halt(_ context.Context, stop pause.Stop) int {
	if h.curator == nil {
		return 0
	}
	why := strs.Capital(stop.Scope()) + " was paused"
	if since := stop.Since(); since != "" {
		why += " " + since
	}
	return h.curator.HaltPaused(stop.Profile, why+", so the curator stopped. Changes made so far are saved in Runs.")
}
