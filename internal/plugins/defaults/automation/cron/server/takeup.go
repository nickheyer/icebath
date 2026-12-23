package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// TakeUp decides how a job run cut off by an icebath exit is handled: it is never resumed or repeated, because whether it already did
// its work is unknown and a second run could repeat what the first one did. The runner books the cut-off run as interrupted, Ended books
// it on its job with its failure delivered (interrupted.go), and the job runs again at its next scheduled time.
func (s *Scheduler) TakeUp(context.Context, *config.Config, runner.Cut) runner.Taking {
	return runner.Taking{Way: runner.TakeFail}
}
