package update

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Timeouts for service manager restart and query operations.
const (
	restartWait = 90 * time.Second
	managerWait = 30 * time.Second
)

// system runs a system command with an empty stdin.
func system(ctx context.Context, argv ...string) error {
	return systemWith(ctx, "", argv...)
}

// systemWith runs a system command with stdin input and returns a concise error on failure.
func systemWith(ctx context.Context, stdin string, argv ...string) error {
	ctx, cancel := context.WithTimeout(ctx, managerWait)
	defer cancel()
	cmd := proc.Helper(ctx, nil, argv...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		said := strings.TrimSpace(string(out))
		if said == "" {
			said = err.Error()
		}
		return fmt.Errorf("%s failed: %s", strings.Join(argv, " "), tail(said, 4))
	}
	return nil
}

// systemOutput runs a system command with an empty stdin and returns its standard output.
func systemOutput(ctx context.Context, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, managerWait)
	defer cancel()
	out, err := proc.Helper(ctx, nil, argv...).Output()
	return string(out), err
}

// samePath reports whether a and b name the same file once symlinks are resolved, ignoring case on Windows.
func samePath(a, b string) bool {
	x, y := fsx.Resolved(a), fsx.Resolved(b)
	return x == y || runtime.GOOS == "windows" && strings.EqualFold(x, y)
}

// cameBack polls until a supervised process started after since runs a build that serves built, or returns false on timeout.
func cameBack(ctx context.Context, id string, sup install.Supervisor, built install.Build, since time.Time, checkout string) bool {
	return cameBackWithin(ctx, id, sup, built, since, checkout, restartWait)
}

// cameBackWithin is cameBack with the time the process gets to come back. The process is another program with no change feed to wait
// on, so the registry is looked at each second.
func cameBackWithin(ctx context.Context, id string, sup install.Supervisor, built install.Build, since time.Time, checkout string,
	wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		for _, p := range install.OfInstall(install.Processes(), id) {
			if p.Supervisor == sup && p.Since.After(since) && serves(p.Build, built, checkout) {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	return false
}

// restartCommand returns the manual restart command for a supervisor.
func restartCommand(sup install.Supervisor) string {
	switch sup.Kind {
	case install.Systemd:
		if sup.Scope == "user" {
			return "systemctl --user restart " + sup.Name
		}
		return "sudo systemctl restart " + sup.Name
	case install.Launchd:
		return "launchctl kickstart -k " + sup.Scope + "/" + sup.Name
	case install.Service:
		return "Restart-Service -Name " + sup.Name
	case install.Runit:
		if sup.Name != "" {
			return "sv restart " + filepath.Join(sup.Scope, sup.Name)
		}
	case install.S6:
		if sup.Name != "" {
			return "s6-svc -r " + filepath.Join(sup.Scope, sup.Name)
		}
	case install.Task:
		return "/service restart"
	}
	return "icebath server"
}

// launched returns the program the service definition of sup launches, read by the service discovery of the settings folder the server
// under sup serves, or empty when no live server runs under sup or its definition cannot be read.
func launched(ctx context.Context, sup install.Supervisor) string {
	dir := ""
	for _, p := range install.Processes() {
		if p.Purpose == install.Server && p.Supervisor == sup {
			dir = p.Settings
		}
	}
	if dir == "" {
		return ""
	}
	unit, has, err := install.UnitOf(ctx, dir)
	if !has || unit.Kind != sup.Kind || unit.Name != sup.Name {
		return ""
	}
	if refusal, ok := errors.AsType[*install.Refusal](err); err != nil && (!ok || refusal.Conflict) {
		return ""
	}
	return unit.Program
}
