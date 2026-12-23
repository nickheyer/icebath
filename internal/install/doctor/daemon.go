package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/install"
)

type daemon struct {
	daemon *install.Daemon
}

// RegisterDaemon adds the check of the background service of the daemon's settings folder to host.
func RegisterDaemon(host *doctor.Doctor, d *install.Daemon) {
	host.Register(daemon{daemon: d})
}

func (d daemon) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "install.daemon", Title: "Background service", Area: doctor.AreaInstall, Order: 47, Run: d.run}}
}

// run checks that the installed background service can be used: its service manager answers, it starts this icebath, its last run
// did not fail and it starts by itself. A folder without a service has nothing to check.
func (d daemon) run(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	standing := d.daemon.Look(ctx)
	if standing.Refusal != nil {
		return []doctor.Finding{{Status: doctor.Warn, Text: "The background service cannot be used", Key: standing.Refusal.Code,
			Fix: standing.Refusal.Said}}, nil
	}
	if !standing.Installed {
		return nil, nil
	}
	unit := standing.Unit
	var out []doctor.Finding
	if unit.Stale() {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The background service starts another icebath program", Detail: unit.Program,
			Key: "stale", Fix: "Run /service install to point " + unit.Said() + " at this icebath, then /service restart."})
	}
	if unit.State == install.UnitFailed {
		detail := unit.Said()
		if tail := unit.Tail(ctx); tail != "" {
			detail += ". It printed:\n" + tail
		}
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The last run of the background service failed", Detail: detail,
			Key: "failed", Fix: "Fix the cause it printed, or find it in the log of the service, then run /service start."})
	}
	if !unit.Enabled && !unit.Manual {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The background service does not start by itself", Detail: unit.Said(),
			Key: "disabled", Fix: "Run /service install to turn it on again, or turn it on with the service manager."})
	}
	if unit.Outdated() {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The service manager runs an earlier definition of the background service",
			Detail: unit.File, Key: "outdated", Fix: "Run /service restart, which loads the definition on disk."})
	}
	if standing.Live && !standing.Serving && standing.Server.Supervisor.Kind == "" {
		fix := "Run /service restart to stop that server and let the service take over."
		if unit.Kind == install.Task && unit.Scope == install.StartupScope {
			fix = "Stop that server, then sign out and in again, so the Startup folder entry starts the service."
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A server started by hand holds the settings folder of the background service",
			Key: "unmanaged", Fix: fix})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The background service is " + unit.Said() + ", " + unit.State})
	}
	return out, nil
}
