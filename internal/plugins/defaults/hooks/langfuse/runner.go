package langfuse

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The traces are sent by a service of this icebath, which stops after the runs so what their turns ended with goes out too, and keeps on
// disk what Langfuse did not take by then
func registerRunner(registry *runner.Registry, traced *traces.Traces) {
	registry.Register(traced)
}
