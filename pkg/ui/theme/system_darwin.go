//go:build darwin

package theme

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"
)

// Whether the desktop asks programs for light colors, as macOS says it, alpha's way: AppleInterfaceStyle is Dark in dark mode and unset in
// light mode; false where it can't be asked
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
