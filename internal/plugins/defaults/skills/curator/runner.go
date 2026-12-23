// Background runner registration for curator merge passes, scheduled curation, and profile lock coordination.
package curator

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

func registerRunner(registry *runner.Registry, curator *server.Curator) {
	registry.Register(curator)
}
