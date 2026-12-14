package curator

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/server"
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
	return h.curator.HaltPaused(stop.Profile, stop.Notice())
}
