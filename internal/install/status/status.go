package status

import (
	"cmp"
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

type report struct{}

func Register(host *status.Status) {
	host.Register(report{})
}

// Sections reports installation method, location, package manager metadata, and container details.
func (report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	in := install.Current()
	row := status.Row{Label: "Install method", Value: cmp.Or(in.Said(), string(in.Method))}
	held, ok := in.Held()
	// Avoid duplicating the folder row when a package manager already reports it.
	if in.Tree != "" && (!ok || held.Folder == "") {
		row.Rows = append(row.Rows, status.Row{Label: "Folder", Value: in.Tree})
	}
	if !in.Stamp.Completed.IsZero() {
		row.Rows = append(row.Rows, status.Row{Label: "Installed", Value: in.Stamp.Completed.Local().Format(time.DateTime)})
	}
	if in.Checkout != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Checkout", Value: in.Checkout})
	}
	if in.Method == install.Image {
		row.Rows = append(row.Rows, image()...)
	}
	if !ok {
		if in.Package != "" {
			row.Rows = append(row.Rows, status.Row{Label: "Package", Value: in.Package})
		}
		return []status.Section{{Name: status.Icebath, Rows: []status.Row{row}}}
	}
	if held.Folder != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Folder", Value: held.Folder})
	}
	if held.Version != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Recorded version", Value: held.Version})
	}
	who := "This user"
	if held.Machine {
		who = "All users"
	}
	row.Rows = append(row.Rows, status.Row{Label: "Installed for", Value: who})
	if held.Command != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Command", Value: held.Command})
	}
	if held.Record != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Record", Value: held.Record})
	}
	if held.Lost {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, held.By+" no longer lists icebath and will skip it on updates. "+held.Repair)
	}
	return []status.Section{{Name: status.Icebath, Rows: []status.Row{row}}}
}
