package googlemeet

import (
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
)

type tasks struct{}

// registerAuxiliary registers the auxiliary task used to summarize completed calls.
func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return meet.Tasks()
}
