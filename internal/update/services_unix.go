//go:build !windows

package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/install"
)

// restart restarts a supervised server via systemd, launchd, or runit.
func restart(ctx context.Context, sup install.Supervisor, self bool, sudo func(ctx context.Context, argv []string) ([]string, string,
	error)) error {
	switch sup.Kind {
	case install.Systemd:
		argv, stdin := []string{"systemctl", "restart", "--no-block", sup.Name}, ""
		switch {
		case sup.Scope == "user":
			argv = []string{"systemctl", "--user", "restart", "--no-block", sup.Name}
		case os.Geteuid() != 0:
			var err error
			if argv, stdin, err = sudo(ctx, append([]string{"sudo"}, argv...)); err != nil {
				return err
			}
		}
		return systemWith(ctx, stdin, argv...)
	case install.Launchd:
		return system(ctx, "launchctl", "kickstart", "-k", sup.Scope+"/"+sup.Name)
	case install.Runit:
		if sup.Name == "" {
			break
		}
		// Terminate self so runsv restarts the process; restart other services directly.
		if self {
			return system(ctx, "sv", "term", filepath.Join(sup.Scope, sup.Name))
		}
		return system(ctx, "sv", "restart", filepath.Join(sup.Scope, sup.Name))
	}
	return errors.New("No supported service manager found for this server.")
}
