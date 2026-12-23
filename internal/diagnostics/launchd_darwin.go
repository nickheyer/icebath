//go:build darwin

package diagnostics

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// exitTimeout returns launchd's live exit timeout for the job that runs this process, from the "exit timeout = N" line of launchctl
// print. It returns false when launchd does not run this process, launchctl fails, or the line is missing.
func exitTimeout(ctx context.Context) (time.Duration, bool) {
	sup := install.Supervised()
	if sup.Kind != install.Launchd || sup.Name == "" {
		return 0, false
	}
	domain := sup.Scope
	if domain == "" {
		domain = "gui/" + strconv.Itoa(os.Getuid())
		if os.Getuid() == 0 {
			domain = "system"
		}
	}
	bounded, cancel := context.WithTimeout(ctx, launchdAsk)
	defer cancel()
	out, err := proc.Helper(bounded, nil, "launchctl", "print", domain+"/"+sup.Name).Output()
	if err != nil {
		return 0, false
	}
	for line := range strings.Lines(string(out)) {
		name, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(name) != "exit timeout" {
			continue
		}
		seconds, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || seconds <= 0 {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	return 0, false
}
