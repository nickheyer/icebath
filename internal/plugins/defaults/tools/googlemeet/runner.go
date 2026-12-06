package googlemeet

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The calls are driven by a service of each icebath, which takes up the calls the profiles want and follows the calls asked of peers; it
// is the source the deliveries of the summaries name
func registerRunner(registry *runner.Registry, calls *meet.Meet) {
	registry.Register(calls)
}
