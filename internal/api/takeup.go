package api

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// Failure reason recorded for API runs interrupted by process exit.
const cutOff = "The server exited before the run finished. Submit a new request to retry."

// TakeUp marks interrupted API runs as failed rather than resuming them automatically, leaving retries to the caller.
func (a *API) TakeUp(context.Context, *config.Config, runner.Cut) runner.Taking {
	return runner.Taking{Way: runner.TakeFail, Why: cutOff}
}
