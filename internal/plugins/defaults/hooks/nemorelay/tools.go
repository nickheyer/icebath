package nemorelay

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

type pipeline struct {
	runtimes *runtimes.Runtimes
}

func registerTools(registry *tools.Registry, rt *runtimes.Runtimes) {
	registry.Register(pipeline{runtimes: rt})
}

func (pipeline) Tools() []tools.Def { return nil }

// Every tool call of a profile with NeMo Relay on goes through the tool pipeline of its plugins, which may change its arguments, refuse it
// or answer in its place. A call of a profile with Relay off, or whose plugins manage nothing, runs as it would
func (p pipeline) Wrap(ctx context.Context, def tools.Def, call *tools.Call, next func(ctx context.Context, args map[string]any) string) string {
	return p.runtimes.Tool(ctx, def, call, next)
}
