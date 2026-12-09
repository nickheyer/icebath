//go:build !linux && !darwin && !windows

package clock

import "time"

// No clock that counts suspend is read on the other systems, so Deadline counts by the monotonic clock from the moment the package loaded
func counted() (time.Duration, bool) {
	return 0, false
}
