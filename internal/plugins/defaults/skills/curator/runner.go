// The curator as the runner host sees it: the source of its merge passes, the work it does on its own while a long-lived server runs, and
// its run of a profile stopped before the profile's folder moves or goes
package curator

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

func registerRunner(registry *runner.Registry, curator *server.Curator) {
	registry.Register(curator)
}
