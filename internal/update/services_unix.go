//go:build !windows

package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/install"
)

// restart restarts a supervised server via systemd, launchd, runit or s6. self restarts this process: runit and s6 stop it so their
// supervisor starts it again, while another server is restarted by the supervisor directly.
func restart(ctx context.Context, sup install.Supervisor, self bool, sudo func(ctx context.Context, argv []string) ([]string, string,
	error)) error {
	switch sup.Kind {
	case install.Systemd:
		// A unit systemd holds as failed is reset first, so an earlier failure does not refuse the restart.
		switch {
		case sup.Scope == "user":
			system(ctx, "systemctl", "--user", "reset-failed", sup.Name)
		case os.Geteuid() == 0:
			system(ctx, "systemctl", "reset-failed", sup.Name)
		}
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
		return restartLaunchd(ctx, sup)
	case install.Runit:
		if sup.Name == "" {
			break
		}
		if self {
			return system(ctx, "sv", "term", filepath.Join(sup.Scope, sup.Name))
		}
		return system(ctx, "sv", "restart", filepath.Join(sup.Scope, sup.Name))
	case install.S6:
		if sup.Name == "" {
			break
		}
		// s6-overlay keeps s6-svc where only its supervision tree has it on the search path.
		if self {
			return system(ctx, install.S6Program("s6-svc"), "-t", filepath.Join(sup.Scope, sup.Name))
		}
		return system(ctx, install.S6Program("s6-svc"), "-r", "-u", filepath.Join(sup.Scope, sup.Name))
	}
	return errors.New("No supported service manager found for this server.")
}

// restartLaunchd restarts the launchd job sup through the service discovery of the settings folder its server serves, which loads the
// job's file again when launchd holds an older definition, as after an update rewrote it: launchd restarts a job in place from the
// definition it holds. A job no settings folder's discovery matches is restarted in place.
func restartLaunchd(ctx context.Context, sup install.Supervisor) error {
	for _, p := range install.Processes() {
		if p.Purpose != install.Server || p.Supervisor != sup {
			continue
		}
		if unit, has, err := install.UnitOf(ctx, p.Settings); err == nil && has && unit.Kind == install.Launchd && unit.Name == sup.Name {
			return unit.Restart(ctx)
		}
	}
	return system(ctx, "launchctl", "kickstart", "-k", sup.Scope+"/"+sup.Name)
}
