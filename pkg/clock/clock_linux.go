package clock

import (
	"time"

	"golang.org/x/sys/unix"
)

// CLOCK_BOOTTIME, the monotonic clock of Linux that also counts the time the computer was suspended, which the one Go's own time reads
// leaves out. false when the kernel refuses it
func counted() (time.Duration, bool) {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts) != nil {
		return 0, false
	}
	return time.Duration(ts.Nano()), true
}
