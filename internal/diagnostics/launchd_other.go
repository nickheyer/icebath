//go:build !darwin

package diagnostics

import (
	"context"
	"time"
)

// exitTimeout returns false: launchd runs processes on macOS only.
func exitTimeout(context.Context) (time.Duration, bool) {
	return 0, false
}
