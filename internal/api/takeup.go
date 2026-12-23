package api

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// Failure reason recorded for API runs interrupted by process exit.
const cutOff = "The server exited before the run finished. Submit a new request to retry."

// TakeUp decides what happens to an API run the server left behind. A run still waiting for its turn ran nothing, so it runs once in
// the next process: always after a crash, and at shutdown only for /v1/runs runs, whose callers poll for the outcome instead of waiting
// on a connection that is closing (those callers are told to resend). A run that had started may have done part of its work, so it is
// marked failed and the retry is left to the caller. A /v1/runs run that reruns here is tracked again, so its status and event stream
// follow the rerun to its end.
func (a *API) TakeUp(_ context.Context, cfg *config.Config, cut runner.Cut) runner.Taking {
	if cut.Record.State != runner.Waiting || cut.Stopping && cut.Request.Origin != runsOrigin {
		return runner.Taking{Way: runner.TakeFail, Why: cutOff}
	}
	taking := runner.Taking{Way: runner.TakeRerun, Request: cut.Again()}
	if !cut.Stopping && cut.Request.Origin == runsOrigin {
		a.retrack(cfg, cut, &taking)
	}
	return taking
}
