package googlemeet

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// registerRunner registers the Meet service runner that drives local calls and tracks peer call summaries.
func registerRunner(registry *runner.Registry, calls *meet.Meet) {
	registry.Register(calls)
}
