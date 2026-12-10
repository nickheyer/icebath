package update

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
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

// cameBack polls until a supervised process runs built after since, or returns false on timeout.
func cameBack(ctx context.Context, id string, sup install.Supervisor, built install.Build, since time.Time) bool {
	deadline := time.Now().Add(restartWait)
	for time.Now().Before(deadline) {
		for _, p := range install.OfInstall(install.Processes(), id) {
			if p.Supervisor == sup && p.Since.After(since) && p.Build.Commit == built.Commit && p.Build.Version == built.Version {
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
	}
	return "icebath server"
}
