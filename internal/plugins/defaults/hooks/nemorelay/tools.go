package nemorelay

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

type pipeline struct {
	runtimes *runtimes.Runtimes
}

func registerTools(registry *tools.Registry, rt *runtimes.Runtimes) {
	registry.Register(pipeline{runtimes: rt})
}

func (pipeline) Tools() []tools.Def { return nil }

// Wrap routes tool calls through the profile's NeMo Relay plugin pipeline when enabled.
func (p pipeline) Wrap(ctx context.Context, def tools.Def, call *tools.Call, next func(ctx context.Context, args map[string]any) string) string {
	return p.runtimes.Tool(ctx, def, call, next)
}
