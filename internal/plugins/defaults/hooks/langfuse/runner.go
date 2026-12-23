package langfuse

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// registerRunner registers the Langfuse exporter service so pending traces flush on shutdown.
func registerRunner(registry *runner.Registry, traced *traces.Traces) {
	registry.Register(traced)
}
