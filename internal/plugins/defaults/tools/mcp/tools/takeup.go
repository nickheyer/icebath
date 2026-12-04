package tools

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// What becomes of the run of an event of an MCP server an icebath left cut off: its session goes on from where it was, told it was cut
// off, as the server posts the event no more. Its result goes where the subscription delivers, as any run's
func (s *Subscribing) TakeUp(_ context.Context, _ *config.Config, cut runner.Cut) runner.Taking {
	return runner.Taking{Way: runner.TakeResume, Request: cut.Resumed()}
}
