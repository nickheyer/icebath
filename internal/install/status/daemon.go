package status

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

type daemon struct {
	daemon *install.Daemon
}

// RegisterDaemon adds the background service of the daemon's settings folder to the status report.
func RegisterDaemon(host *status.Status, d *install.Daemon) {
	host.Register(daemon{daemon: d})
}

// Sections reports the installed background service, its state and what its service manager refuses.
func (d daemon) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	standing := d.daemon.Look(ctx)
	row := status.Row{Label: "Background service", Value: "Not installed"}
	switch {
	case standing.Installed:
		unit := standing.Unit
		row.Value = unit.Said() + ", " + unit.State
		if unit.File != "" {
			row.Rows = append(row.Rows, status.Row{Label: "Definition", Value: unit.File})
		}
		row.Rows = append(row.Rows, status.Row{Label: "Program", Value: unit.Program})
		if unit.State == install.UnitFailed || unit.Stale() {
			row.Mark = status.Warn
		}
	case standing.Backend == "":
		row.Notes = append(row.Notes, standing.Unavailable)
	}
	if standing.Refusal != nil {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, standing.Refusal.Said)
	}
	row.Notes = append(row.Notes, standing.Notes...)
	return []status.Section{{Name: status.Icebath, Rows: []status.Row{row}}}
}
