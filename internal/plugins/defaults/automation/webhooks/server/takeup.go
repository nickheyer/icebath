package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// What becomes of the run of an event an icebath left cut off, as icebath stops or as one that ended is found: its session goes on from
// where it was, told it was cut off, as the service that posted the event was answered and posts it no more. Its result goes where the
// webhook delivers, as any run's. A run cut off before its session was made runs from the start
func (s *Service) TakeUp(_ context.Context, _ *config.Config, cut runner.Cut) runner.Taking {
	return runner.Taking{Way: runner.TakeResume, Request: cut.Resumed()}
}
