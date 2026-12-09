package clock

import (
	"time"

	"golang.org/x/sys/unix"
)

// CLOCK_MONOTONIC, which on macOS keeps counting while the computer sleeps, unlike the clock Go's own time reads. false when the system
// refuses it
func counted() (time.Duration, bool) {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts) != nil {
		return 0, false
	}
	return time.Duration(ts.Nano()), true
}
