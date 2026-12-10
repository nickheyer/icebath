//go:build darwin

package theme

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"
)

// SystemLight reports whether macOS is using light appearance via AppleInterfaceStyle
// (absent in light mode, "Dark" in dark mode), or ok=false if defaults cannot be queried.
func SystemLight(ctx context.Context) (light, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "defaults", "read", "-g", "AppleInterfaceStyle").Output()
	if exit, ran := errors.AsType[*exec.ExitError](err); ran && exit.ExitCode() == 1 {
		return true, true
	}
	if err != nil {
		return false, false
	}
	return !strings.EqualFold(strings.TrimSpace(string(out)), "dark"), true
}
