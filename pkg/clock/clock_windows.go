package clock

import (
	"time"

	"golang.org/x/sys/windows"
)

// Time since the computer started, sleep and hibernation counted, as GetTickCount64 gives it in milliseconds. Windows always answers
func counted() (time.Duration, bool) {
	return windows.DurationSinceBoot(), true
}
