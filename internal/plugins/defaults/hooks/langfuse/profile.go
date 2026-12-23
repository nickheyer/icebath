package langfuse

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type profileHost struct {
	traces *traces.Traces
}

// registerProfile registers the profile lifecycle handler so queued traces move on rename and drop on delete.
func registerProfile(registry *profile.Registry, traced *traces.Traces) {
	registry.Register(profileHost{traces: traced})
}

func (p profileHost) Delete(name string) error {
	p.traces.Delete(name)
	return nil
}

func (p profileHost) Move(old, renamed string) ([]string, error) {
	p.traces.Move(old, renamed)
	return nil, nil
}
