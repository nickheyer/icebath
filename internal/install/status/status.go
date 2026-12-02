package status

import (
	"cmp"
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/status"
)

type report struct{}

func Register(host *status.Status) {
	host.Register(report{})
}

// How this icebath came onto the computer, under the section of the program in the full report: the installer, package manager, image
// or checkout, the folder it made or keeps the program in, the version a package manager records, who it is installed for and the command
// it runs by
func (report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	in := install.Current()
	row := status.Row{Label: "Installed with", Value: cmp.Or(in.Said(), string(in.Method))}
	held, ok := in.Held()
	// The folder a package manager stamped is inside its package, said once as the package's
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
		row.Rows = append(row.Rows, status.Row{Label: "Version it records", Value: held.Version})
	}
	who := "This user"
	if held.Machine {
		who = "Every user of this computer"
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
		row.Notes = append(row.Notes, held.By+" no longer lists icebath, so it passes icebath by when it updates. "+held.Repair)
	}
	return []status.Section{{Name: status.Icebath, Rows: []status.Row{row}}}
}
