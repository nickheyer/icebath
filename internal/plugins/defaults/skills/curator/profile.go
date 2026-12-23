// Profile lifecycle hooks preventing concurrent profile rename or deletion during active curator runs.
package curator

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/server"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type holder struct {
	curator *server.Curator
}

func registerProfile(registry *profile.Registry, curator *server.Curator) {
	registry.Register(holder{curator: curator})
}

// Curator stores profile state inside the profile directory, which is removed on deletion.
func (holder) Delete(string) error {
	return nil
}

func (h holder) Holds(name string) string {
	return h.curator.Holds(name)
}
