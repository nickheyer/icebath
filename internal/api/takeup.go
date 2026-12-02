package api

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// Why a run of the API an icebath left cut off was not finished, as the program that asks how it stands reads it
const cutOff = "The icebath that ran it ended before the run did, so it was not finished. Start it again to have it done."

// What becomes of a run of the API an icebath left cut off, as icebath stops or as one that ended is found: it is told as cut off and not
// run again, as alpha tells a run its shutdown interrupted, the program that started it being the one that knows whether to start it again
func (a *API) TakeUp(context.Context, *config.Config, runner.Cut) runner.Taking {
	return runner.Taking{Way: runner.TakeFail, Why: cutOff}
}
