package clock

import (
	"time"

	"golang.org/x/sys/unix"
)

// counted returns CLOCK_BOOTTIME on Linux, which includes system suspend time unlike Go's time.Now.
func counted() (time.Duration, bool) {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts) != nil {
		return 0, false
	}
	return time.Duration(ts.Nano()), true
}
