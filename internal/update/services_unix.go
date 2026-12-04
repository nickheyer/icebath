//go:build !windows

package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/install"
)

// Starts a server again through the supervisor that runs it, which stops the old program and starts the new one: systemd without waiting
// for the restart, so a server restarting itself is stopped after it asked, the system's own through sudo as it runs here. Launchd by
// kicking the job, which ends the running one first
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
		// A server ending itself is started again by runsv, as a service it wants up. Another is restarted and waited for
		if self {
			return system(ctx, "sv", "term", filepath.Join(sup.Scope, sup.Name))
		}
		return system(ctx, "sv", "restart", filepath.Join(sup.Scope, sup.Name))
	}
	return errors.New("No service manager this icebath knows runs that server.")
}
