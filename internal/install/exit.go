package install

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// exitLook is how often awaitPolled looks at a process.
const exitLook = 200 * time.Millisecond

// awaitPolled waits until the process pid no longer runs or ctx ends, looking at it on a timer, and reports whether it exited. It serves
// where the system offers no exit notification for a process icebath did not start, or one could not be set up.
func awaitPolled(ctx context.Context, pid int) bool {
	tick := time.NewTicker(exitLook)
	defer tick.Stop()
	for proc.Running(pid) {
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
	return true
}
