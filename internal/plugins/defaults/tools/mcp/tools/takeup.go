package tools

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// TakeUp resumes interrupted MCP event runs from their prior state because the server does not redeliver the event.
func (s *Subscribing) TakeUp(_ context.Context, _ *config.Config, cut runner.Cut) runner.Taking {
	return runner.Taking{Way: runner.TakeResume, Request: cut.Resumed()}
}
