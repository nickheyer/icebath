//go:build !linux && !darwin && !windows

package install

import "context"

// awaitExit waits until the process pid exits or ctx ends, and reports whether it exited. This system offers icebath no exit
// notification for a process it did not start, so the process is looked at on a timer.
func awaitExit(ctx context.Context, pid int) bool {
	return awaitPolled(ctx, pid)
}
