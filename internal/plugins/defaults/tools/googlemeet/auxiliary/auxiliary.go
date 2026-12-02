package auxiliary

import (
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
)

type tasks struct{}

// The summary of each call is written by a helper model of its own, which a person points at the model they want in the settings of
// helper models
func Register(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return meet.Tasks()
}
