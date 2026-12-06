// The curator as profiles come and go: a run of it going on holds the profile's folder from a rename or a delete in any icebath
package curator

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/server"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type holder struct {
	curator *server.Curator
}

func registerProfile(registry *profile.Registry, curator *server.Curator) {
	registry.Register(holder{curator: curator})
}

// The curator keeps what it knows of a profile in the profile's folder, deleted with it
func (holder) Delete(string) error {
	return nil
}

func (h holder) Holds(name string) string {
	return h.curator.Holds(name)
}
