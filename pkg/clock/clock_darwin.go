package clock

import (
	"time"

	"golang.org/x/sys/unix"
)

// counted returns CLOCK_MONOTONIC on macOS, which continues advancing during system sleep.
func counted() (time.Duration, bool) {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts) != nil {
		return 0, false
	}
	return time.Duration(ts.Nano()), true
}
