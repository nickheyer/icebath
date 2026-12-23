package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// TakeUp resumes interrupted webhook runs from their saved session state and delivers the result to the configured destinations.
func (s *Service) TakeUp(_ context.Context, _ *config.Config, cut runner.Cut) runner.Taking {
	return runner.Taking{Way: runner.TakeResume, Request: cut.Resumed()}
}
