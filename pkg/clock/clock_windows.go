package clock

import (
	"time"

	"golang.org/x/sys/windows"
)

// counted returns elapsed uptime including sleep and hibernation via GetTickCount64.
func counted() (time.Duration, bool) {
	return windows.DurationSinceBoot(), true
}
