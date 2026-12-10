//go:build !linux && !darwin && !windows

package clock

import "time"

// counted returns false on unsupported platforms so Deadline falls back to process monotonic time.
func counted() (time.Duration, bool) {
	return 0, false
}
